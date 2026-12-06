//! Application-owned daemon startup and attachment maintenance.
use mj_controller::controller::ControllerStoreGuard;
use mj_core::config::{ConfigLayout, DaemonRuntime, DataLayout};
use mj_core::daemon_exit::{
    DaemonExitRecord, daemon_exits_dir, daemon_launch_exit_record_path, format_exit_reason,
    read_daemon_exit_record,
};
use std::collections::HashSet;
use std::ffi::OsString;
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, Ordering};
#[cfg(any(target_os = "linux", target_os = "macos"))]
use std::time::SystemTime;
use tokio_util::sync::CancellationToken;

use anyhow::{Context, Result, anyhow, bail, ensure};
use mj_client::build_identity::{
    BuildIdentity, DaemonBuildOrder, compare_daemon_build, this_build,
};
pub(crate) use mj_client::daemon::*;
pub(crate) use mj_client::executable::process_executable_path;
pub(crate) use mj_daemon::daemon::run_daemon_process;

/// Forward machine-owned commands before touching client stores or credentials.
pub(crate) async fn run_where_daemon_lives(args: &[String], interactive: bool) -> Result<bool> {
    let interactive = interactive && !args.iter().any(|arg| arg == "--json");
    let placement = load_daemon_config().await?;
    if placement.runtime != mj_core::config::DaemonRuntime::Ssh {
        // Lifecycle commands for a host or container daemon run here, through
        // management discovery and the engine. Running them inside the
        // container would start a stopped daemon before reporting on it.
        if args.first().map(String::as_str) == Some("daemon") {
            return Ok(false);
        }
        return container::exec_in_container(args, interactive).await;
    }
    let host = placement
        .host
        .as_deref()
        .context("[daemon] host is required for SSH placement")?;
    ensure!(
        !host.starts_with('-'),
        "[daemon] host cannot be an SSH option"
    );
    let instance = placement.remote_instance();
    let mut discovery_error = None;
    if args == ["daemon", "status"] {
        println!("Daemon host: {host}");
        println!(
            "Daemon instance: {}",
            instance.as_deref().unwrap_or("the remote's own")
        );
        println!(
            "Client config: {}",
            mj_core::config::config_path().display()
        );
        let client = this_build();
        println!("Client build: {}", client.published());
        match mj_client::daemon::ssh::discover(
            &placement,
            instance.as_deref(),
            mj_client::daemon::ssh::DiscoveryIntent::Existing,
        )
        .await
        {
            Ok(endpoint) => {
                let remote = BuildIdentity::parse(&endpoint.build_version)?;
                println!("Daemon build: {}", remote.published());
                println!("same_source: {}", client.same_source(&remote));
            }
            Err(error) => discovery_error = Some(error),
        }
    }
    let mut argv = vec![placement.remote_command().to_owned()];
    if let Some(instance) = instance {
        argv.extend(["--instance".into(), instance]);
    }
    argv.extend_from_slice(args);
    #[cfg(windows)]
    let status = {
        use std::io::{self, IsTerminal};

        let stdout_tty = io::stdout().is_terminal();
        let stderr_tty = io::stderr().is_terminal();
        if !interactive && (!stdout_tty || !stderr_tty) {
            mj_client::daemon::ssh::run_remote_forwarded(
                &placement, host, &argv, stdout_tty, stderr_tty,
            )
            .await
            .context("run SSH command")?
        } else {
            run_remote_inherited(&placement, host, &argv, interactive).await?
        }
    };
    #[cfg(not(windows))]
    let status = run_remote_inherited(&placement, host, &argv, interactive).await?;
    if status.code() == Some(127) {
        eprintln!(
            "[daemon] remote_command {:?} was not found on {host}; install mj remotely with scripts/install.sh (or install the same release)",
            placement.remote_command()
        );
    }
    if !status.success() {
        std::process::exit(status.code().unwrap_or(1));
    }
    if let Some(error) = discovery_error {
        eprintln!("Daemon build unavailable: {error:#}");
    }
    Ok(true)
}

async fn run_remote_inherited(
    placement: &mj_core::config::DaemonConfig,
    host: &str,
    argv: &[String],
    interactive: bool,
) -> Result<std::process::ExitStatus> {
    let mut command = std::process::Command::new("ssh");
    if interactive {
        command.arg("-t");
    }
    command
        .args(&placement.ssh_args)
        .arg(host)
        .arg(mj_core::targets::daemon_login_command(argv));
    mj_core::runtime::spawn_blocking(move || mj_core::subprocess::run_inherited(&mut command))
        .await
        .context("SSH command task panicked")?
}

pub(crate) mod choice;
pub(crate) mod container;
pub(crate) mod wait_exit;
use std::fs::{self, OpenOptions};
use std::path::{Path, PathBuf};
use std::time::{Duration, Instant};
const DEV_RESTART_STALE_DAEMON_ENV: &str = "MJ_DEV_RESTART_STALE_DAEMON";
/// How long a launched daemon may take to publish its endpoint before the
/// client says out loud that startup is still running. Startup opens the store,
/// applies migrations, pins worker sources and reconciles interrupted sessions
/// before it can answer anything, so a busy machine or a large instance can
/// pass this point and still be healthy.
const START_NOTICE_DELAY: Duration = Duration::from_secs(8);
/// Large stores can take more than a minute to rebuild a table during an
/// upgrade. Keep startup bounded while allowing those migrations to finish.
const START_TIMEOUT: Duration = Duration::from_secs(300);
enum NoticeSink {
    Splash(u64, tokio::sync::mpsc::UnboundedSender<String>),
    Dashboard(mj_chat::chat::Notices),
}

struct RouterState {
    terminal_owned: bool,
    sink: Option<NoticeSink>,
    buffered: Vec<String>,
    next_route: u64,
    #[cfg(test)]
    stderr: Option<Vec<String>>,
}

static TERMINAL_NOTICES: std::sync::Mutex<RouterState> = std::sync::Mutex::new(RouterState {
    terminal_owned: false,
    sink: None,
    buffered: Vec::new(),
    next_route: 0,
    #[cfg(test)]
    stderr: None,
});

#[cfg(test)]
pub(crate) static NOTICE_TEST_LOCK: tokio::sync::Mutex<()> = tokio::sync::Mutex::const_new(());

#[cfg(test)]
pub(crate) fn capture_notice_stderr() {
    TERMINAL_NOTICES.lock().unwrap().stderr = Some(Vec::new());
}

#[cfg(test)]
pub(crate) fn take_notice_stderr() -> Vec<String> {
    TERMINAL_NOTICES.lock().unwrap().stderr.take().unwrap()
}

pub(crate) fn emit_terminal_notice(message: String) {
    let mut state = TERMINAL_NOTICES
        .lock()
        .unwrap_or_else(std::sync::PoisonError::into_inner);
    match state.sink.as_ref() {
        Some(NoticeSink::Splash(_, sender)) => match sender.send(message) {
            Ok(()) => return,
            Err(error) => {
                let message = error.0;
                if state.terminal_owned {
                    tracing::info!(notice = %message, "terminal notice dropped after splash closed");
                    return;
                }
                write_notice_stderr(&mut state, message);
                return;
            }
        },
        Some(NoticeSink::Dashboard(notices)) => {
            // Keep TERMINAL_NOTICES held across `notices.set` so live delivery
            // stays serialized with `route_notices_to_dashboard`'s backlog drain.
            // `mj_chat::Notices` only locks its leaf slot mutex and cannot call
            // back into `mj-cli`.
            notices.set(message);
            return;
        }
        None if state.terminal_owned => {
            tracing::info!(notice = %message, "terminal notice buffered");
            state.buffered.push(message);
            return;
        }
        None => {}
    }
    write_notice_stderr(&mut state, message);
}

fn write_notice_stderr(_state: &mut RouterState, message: String) {
    #[cfg(test)]
    if let Some(stderr) = &mut _state.stderr {
        stderr.push(message);
        return;
    }
    eprintln!("{message}");
}

fn startup_notice(message: String) {
    tracing::info!(notice = %message, "daemon startup notice");
    emit_terminal_notice(message);
}

/// Holds notice routing until after the terminal has been restored.
pub(crate) struct TerminalNoticeOwnership;

impl TerminalNoticeOwnership {
    pub(crate) fn claim() -> Self {
        let mut state = TERMINAL_NOTICES
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        assert!(!state.terminal_owned, "terminal is already owned");
        state.terminal_owned = true;
        Self
    }
}

impl Drop for TerminalNoticeOwnership {
    fn drop(&mut self) {
        let mut state = TERMINAL_NOTICES
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        state.terminal_owned = false;
        state.sink = None;
        state.buffered.clear();
    }
}

pub(crate) fn route_notices_to_dashboard(notices: mj_chat::chat::Notices) {
    let mut state = TERMINAL_NOTICES
        .lock()
        .unwrap_or_else(std::sync::PoisonError::into_inner);
    for message in state.buffered.drain(..) {
        notices.set(message);
    }
    state.sink = Some(NoticeSink::Dashboard(notices));
}

/// Sends startup notices to the returned receiver until the route drops.
pub(crate) struct StartupNoticeRoute(u64);

impl StartupNoticeRoute {
    pub(crate) fn open() -> (Self, tokio::sync::mpsc::UnboundedReceiver<String>) {
        let (sender, receiver) = tokio::sync::mpsc::unbounded_channel();
        let mut state = TERMINAL_NOTICES
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        state.next_route = state.next_route.wrapping_add(1);
        let id = state.next_route;
        for message in state.buffered.drain(..) {
            let _ = sender.send(message); // Receiver was just created and is still alive.
        }
        state.sink = Some(NoticeSink::Splash(id, sender));
        (Self(id), receiver)
    }
}

impl Drop for StartupNoticeRoute {
    fn drop(&mut self) {
        let mut state = TERMINAL_NOTICES
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        if matches!(&state.sink, Some(NoticeSink::Splash(id, _)) if *id == self.0) {
            state.sink = None;
        }
    }
}

/// The splash replaces its status line; other notices remain infrequent.
fn startup_notice_interval() -> Duration {
    let state = TERMINAL_NOTICES
        .lock()
        .unwrap_or_else(std::sync::PoisonError::into_inner);
    if matches!(state.sink, Some(NoticeSink::Splash(..))) {
        Duration::from_secs(1)
    } else {
        Duration::from_secs(30)
    }
}

/// The daemon startup lock held exclusively: the only hold under which a
/// client may start, stop or replace the daemon.
#[derive(Debug)]
pub(crate) struct DaemonStartGuard {
    _lock: StartLock,
}

/// Proof that the startup lock is held for the duration of an operation.
struct StartLockHeld<'a>(std::marker::PhantomData<&'a DaemonStartGuard>);

impl<'a> From<&'a DaemonStartGuard> for StartLockHeld<'a> {
    fn from(_: &'a DaemonStartGuard) -> Self {
        Self(std::marker::PhantomData)
    }
}

impl StartLockHeld<'_> {
    /// The migration receiver owns the real lock until its callback returns.
    #[cfg(unix)]
    fn already_held() -> Self {
        Self(std::marker::PhantomData)
    }
}

/// The daemon startup lock held shared: enough to use the running daemon,
/// never to start or replace one. Any number of clients hold it at once, and
/// none of them while a client holds it exclusively.
#[derive(Debug)]
struct SharedStartGuard {
    _lock: StartLock,
}

type StartLock = mj_core::file_lock::FileLock;

fn run_cancellable<'a, T: 'a>(
    cancelled: Option<&'a AtomicBool>,
    work: impl Future<Output = Result<T>> + 'a,
) -> impl Future<Output = Result<T>> + 'a {
    // Boxing before constructing the wrapper keeps nested startup futures off
    // the task's stack, including their initial, unpolled state.
    let work = Box::pin(work);
    async move {
        let Some(cancelled) = cancelled else {
            return work.await;
        };
        ensure!(
            !cancelled.load(Ordering::Relaxed),
            "daemon restart cancelled"
        );
        tokio::select! {
            biased;
            () = async {
                while !cancelled.load(Ordering::Relaxed) {
                    tokio::time::sleep(RETRY_DELAY).await;
                }
            } => bail!("daemon restart cancelled"),
            result = work => result,
        }
    }
}

pub(crate) async fn acquire_start_guard(path: PathBuf) -> Result<DaemonStartGuard> {
    acquire_start_lock(path, false)
        .await
        .map(|lock| DaemonStartGuard { _lock: lock })
}

async fn acquire_shared_start_guard(path: PathBuf) -> Result<SharedStartGuard> {
    acquire_start_lock(path, true)
        .await
        .map(|lock| SharedStartGuard { _lock: lock })
}

async fn acquire_start_lock(path: PathBuf, shared: bool) -> Result<StartLock> {
    let asked = tokio::time::Instant::now();
    let prewarm_at = asked + START_NOTICE_DELAY.saturating_sub(BLOCKER_PREWARM_LEAD);
    let mut notice_at = asked + START_NOTICE_DELAY;
    let mut blockers = PendingBlockers::default();
    loop {
        let path = path.clone();
        let guard = mj_core::runtime::spawn_blocking(move || -> Result<Option<StartLock>> {
            if let Some(parent) = path.parent() {
                mj_core::config::create_owner_only_directory(parent)?;
            }
            let mut options = OpenOptions::new();
            options.create(true).read(true).write(true);
            #[cfg(unix)]
            {
                use std::os::unix::fs::OpenOptionsExt;
                options.mode(0o600);
            }
            let file = options.open(&path).context("open daemon startup lock")?;
            let locked = if shared {
                file.try_lock_shared()
            } else {
                file.try_lock()
            };
            match locked {
                Ok(()) => Ok(Some(StartLock::new(file))),
                Err(std::fs::TryLockError::WouldBlock) => Ok(None),
                Err(std::fs::TryLockError::Error(error)) => {
                    Err(error).context("lock daemon startup")
                }
            }
        })
        .await
        .context("daemon startup lock task failed")??;
        if let Some(guard) = guard {
            let waited = asked.elapsed();
            if waited >= LOGGED_PHASE {
                tracing::info!(
                    waited_ms = waited.as_millis(),
                    shared,
                    "waited for the daemon startup lock another client held"
                );
            }
            return Ok(guard);
        }
        let now = tokio::time::Instant::now();
        if now >= notice_at {
            startup_notice(shared_handoff_notice(
                blockers.refresh(running_daemon_blockers).await,
            ));
            notice_at = now + startup_notice_interval();
        } else if now >= prewarm_at {
            blockers.ensure_started(running_daemon_blockers);
        }
        tokio::time::sleep(RETRY_DELAY).await;
    }
}

/// The line shown while another client holds the startup lock. When that
/// client is replacing the daemon, the running daemon names what the handoff
/// is waiting for, so this client can say it too.
fn shared_handoff_notice(blockers: Option<&[String]>) -> String {
    match blockers {
        Some(blockers) => format!(
            "Mjolnir is waiting for another client to finish the daemon handoff; the running daemon is finishing: {}.",
            blockers.join(", ")
        ),
        None => "Mjolnir is waiting for another client to finish the daemon handoff.".to_owned(),
    }
}

/// Whether the daemon identified by `instance_id` has exited or been
/// replaced, as after an automatic upgrade.
pub(crate) async fn daemon_was_replaced(instance_id: &str) -> bool {
    match connect_existing().await {
        Ok(mut client) => match client.identity().await {
            Ok(identity) => identity.instance_id != instance_id,
            Err(_) => true,
        },
        Err(_) => true,
    }
}

/// What the running daemon, if any, reports as holding a handoff open.
async fn running_daemon_blockers() -> Option<Vec<String>> {
    let metadata = mj_core::runtime::spawn_blocking(read_metadata_any)
        .await
        .ok()?
        .ok()?;
    upgrade_blockers(&metadata).await
}

/// Startup phases shorter than this are not logged; longer ones always are,
/// so a slow replacement leaves a record of where its time went.
const LOGGED_PHASE: Duration = Duration::from_millis(250);

pub async fn connect_or_start() -> Result<DaemonClient> {
    connector::DaemonConnector::shared()
        .await?
        .connect_or_start(connect_or_start_local)
        .await
}

async fn connect_or_start_local() -> Result<DaemonClient> {
    let lock_path = DataLayout::current().daemon_start_lock();
    // Most clients find a daemon they can use. Deciding that needs only a
    // shared hold, so a burst of clients reconnecting after a handoff checks
    // the daemon side by side instead of one at a time, which multiplied each
    // check by the number of clients waiting. A shared hold still waits out a
    // client that holds the lock to start or replace the daemon, so every
    // waiter uses the daemon that client publishes.
    if std::env::var_os(DEV_RESTART_STALE_DAEMON_ENV).is_none() {
        let shared = acquire_shared_start_guard(lock_path.clone()).await?;
        if let ExistingDaemon::Use(client) = inspect_existing_daemon(&shared).await? {
            return Ok(client);
        }
    }
    // Starting or replacing the daemon is serialized across clients, and the
    // decision is taken again under the exclusive hold: another client may
    // have published a daemon since the shared check.
    let startup = acquire_start_guard(lock_path).await?;
    let held = Instant::now();
    let connected = connect_or_start_holding(&startup).await;
    // Every other client waits while this one holds the lock, so how long it
    // held it is what they waited for.
    let held = held.elapsed();
    if held >= LOGGED_PHASE {
        tracing::info!(held_ms = held.as_millis(), "held the daemon startup lock");
    }
    connected
}

/// The body of [`connect_or_start`] for a caller that already holds the
/// daemon startup lock.
///
/// That lock is not reentrant within one process, so a caller that needs it
/// held across more than one step — a restart holds it across the stop and the
/// replacement — must come through here instead of calling
/// [`connect_or_start`] again. The guard is taken by reference only so the
/// requirement is visible at every call site.
pub(crate) async fn connect_or_start_holding(startup: &DaemonStartGuard) -> Result<DaemonClient> {
    let mut prepared = PreparedDaemonLaunch::default();
    connect_or_start_prepared(&StartLockHeld::from(startup), &mut prepared, None).await
}

/// The migration receiver holds this instance's exclusive start lock across
/// publication and this call. The lock is owned by the receiver, not this guard.
#[cfg(unix)]
pub(crate) async fn connect_or_start_with_held_start_lock() -> Result<DaemonClient> {
    let mut prepared = PreparedDaemonLaunch::default();
    connect_or_start_prepared(&StartLockHeld::already_held(), &mut prepared, None).await
}

async fn connect_or_start_prepared(
    startup: &StartLockHeld<'_>,
    prepared: &mut PreparedDaemonLaunch,
    mut cancelled: Option<&AtomicBool>,
) -> Result<DaemonClient> {
    run_cancellable(cancelled, async { Ok(()) }).await?;
    maybe_replace_stale_development_daemon(startup, prepared, &mut cancelled).await?;
    let mut prior_unpublished =
        match prepare_existing_daemon(startup, prepared, &mut cancelled).await? {
            PreparedDaemon::Ready(client) => return Ok(client),
            PreparedDaemon::Launch { prior_unpublished } => prior_unpublished,
        };

    // Metadata disappears before shutdown releases the sole-writer lock.
    // Do not launch a child that can only fail to acquire that lock. A
    // container daemon owns a store in its volume, so the host guard is not
    // about it at all.
    run_cancellable(cancelled, prepared.resolve(host_daemon_login_environment)).await?;
    let host_launch = matches!(
        prepared.placement,
        Some((_, ConfiguredPlacement::Host { .. }))
    );
    if host_launch {
        // A fenced store must not get a daemon. The fence is read under the
        // start lock that `mj daemon fence` holds while it writes the row, so
        // a client that waited for the fence sees it here instead of spawning.
        run_cancellable(cancelled, ensure_store_not_fenced()).await?;
        let deadline = Instant::now() + STOP_TIMEOUT;
        loop {
            match prepare_existing_daemon(startup, prepared, &mut cancelled).await? {
                PreparedDaemon::Ready(client) => {
                    match mj_core::daemon_launch::launch_preflight(
                        mj_core::daemon_launch::PreflightObservation::Ready,
                    ) {
                        mj_core::daemon_launch::PreflightDecision::UseReady => return Ok(client),
                        _ => unreachable!(),
                    }
                }
                PreparedDaemon::Launch {
                    prior_unpublished: prior,
                } => prior_unpublished = prior,
            }
            cleanup_launch_files()?;
            let observation = if run_cancellable(cancelled, fenced_store_is_free()).await? {
                mj_core::daemon_launch::PreflightObservation::StoreFree
            } else {
                mj_core::daemon_launch::PreflightObservation::StoreBusy
            };
            match mj_core::daemon_launch::launch_preflight(observation) {
                mj_core::daemon_launch::PreflightDecision::Launch => break,
                mj_core::daemon_launch::PreflightDecision::Wait => {}
                mj_core::daemon_launch::PreflightDecision::UseReady => unreachable!(),
            }
            if Instant::now() >= deadline {
                match mj_core::daemon_launch::launch_readiness(
                    mj_core::daemon_launch::Readiness::DeadlineExpired,
                ) {
                    mj_core::daemon_launch::ReadinessDecision::Failed => {
                        bail!(
                            "controller store is still owned by another process after {}s; daemon startup was not attempted",
                            STOP_TIMEOUT.as_secs()
                        )
                    }
                    _ => unreachable!(),
                }
            }
            run_cancellable(cancelled, async {
                tokio::time::sleep(RETRY_DELAY).await;
                Ok(())
            })
            .await?;
        }
    }

    // A timed-out launch can still be starting, as with ordinary daemon start;
    // releasing admission fences contenders that have not acquired the store yet.
    run_cancellable(cancelled, async { Ok(()) }).await?;
    let admission = if host_launch {
        Some(LaunchAdmission::create()?)
    } else {
        None
    };
    let log_path = DataLayout::current().daemon_log();
    let launched = launch_daemon(
        &log_path,
        prior_unpublished.as_ref(),
        prepared,
        admission.as_ref().map(|admission| admission.id.as_str()),
    )
    .await?;
    let launched_at = Instant::now();
    let label = launched.label();
    tracing::info!(daemon = %label, "launched the daemon");

    let outcome = wait_for_ready_daemon(
        || async { launched.is_alive().await },
        || async {
            if let Some(container) = &launched.container {
                let mut client = connect_ready_container(&container.metadata).await?;
                let identity = request_daemon_identity(&mut client).await?;
                return Ok((client, Some(identity)));
            }
            let mut client = connect_existing().await?;
            ping_daemon(&mut client).await?;
            check_store_readiness().await?;
            Ok((client, None))
        },
        |waited| {
            startup_notice(format!(
                "Mjolnir daemon {label} has been starting for {}s; still waiting.",
                waited.as_secs()
            ));
        },
    )
    .await;
    if let Some(admission) = admission {
        admission.clear()?;
    }
    let reason = match outcome {
        StartupOutcome::Ready((client, identity)) => {
            if let Some(container) = &launched.container
                && let Some(identity) = identity
            {
                if let (Some(address), Some(token)) = (container.api_address, &container.api_token)
                {
                    write_api_endpoint(&ApiEndpointMetadata {
                        address,
                        token: token.clone(),
                        pid: 0,
                        instance_id: identity.instance_id,
                        protocol_version: container.metadata.protocol_version,
                    })?;
                }
                write_launcher_metadata(&container.metadata)?;
            }
            tracing::info!(
                daemon = %label,
                ready_ms = launched_at.elapsed().as_millis(),
                "the launched daemon is ready"
            );
            return Ok(client);
        }
        // A daemon that fails to initialize explains itself in its log and
        // exits without ever publishing an endpoint. That explanation is the
        // answer; the client's own failure to reach the absent endpoint is not.
        StartupOutcome::Exited => {
            launched.stop_failed_service().await;
            // An engine may still finish an interrupted exec. Keep its credentials.
            format!("Mjolnir daemon {label} exited before it was ready")
        }
        StartupOutcome::StillStarting {
            last_error,
            probe_pending,
        } => startup_wait_failure(&label, last_error, probe_pending),
    };
    let (log_path, output) = launched.output_since_launch(&log_path).await;
    Err(launched.failure(reason, output, &log_path))
}

fn startup_wait_failure(
    label: &str,
    last_error: Option<anyhow::Error>,
    probe_pending: bool,
) -> String {
    let mut reason = format!(
        "Mjolnir daemon {label} is still starting after {}s",
        START_TIMEOUT.as_secs()
    );
    if probe_pending {
        reason.push_str(". A readiness probe is still pending");
    }
    if let Some(error) = last_error {
        reason.push_str(&format!(". Last completed probe failed: {error:#}"));
    }
    reason
}

/// The placement of a daemon that predates the `Identity` action.
///
/// This is the legacy 2.65.0 path: those container daemons shared the host's
/// process namespace on Linux, so `/proc/<pid>/environ` named their container.
/// A daemon of this protocol answers for itself instead. Keep this only while
/// an upgrade can start from 2.65.x, and delete it with the legacy launcher.
fn legacy_placement(pid: u32) -> DaemonPlacement {
    if pid == 0 {
        return DaemonPlacement::Container {
            name: "<unknown>".into(),
            runtime: None,
        };
    }
    #[cfg(target_os = "linux")]
    {
        let prefix = format!("{}=", mj_client::daemon::DAEMON_CONTAINER_ENV);
        let container = fs::read(format!("/proc/{pid}/environ"))
            .ok()
            .and_then(|environ| {
                environ
                    .split(|byte| *byte == 0)
                    .find_map(|entry| entry.strip_prefix(prefix.as_bytes()))
                    .map(|name| String::from_utf8_lossy(name).into_owned())
            });
        match container {
            Some(name) => DaemonPlacement::Container {
                name,
                runtime: None,
            },
            None => DaemonPlacement::Host,
        }
    }
    #[cfg(not(target_os = "linux"))]
    DaemonPlacement::Host
}

fn daemon_placement(
    metadata: &DaemonMetadata,
    reported: Option<DaemonPlacement>,
) -> DaemonPlacement {
    reported
        .filter(|placement| metadata.pid != 0 || placement.container().is_some())
        .unwrap_or_else(|| legacy_placement(metadata.pid))
}

/// Publish the host's `daemon.json` for a daemon whose own filesystem is a
/// container volume. The body is owner-only and replaced atomically, like the
/// daemon's own publication.
pub(crate) fn write_launcher_metadata(metadata: &DaemonMetadata) -> Result<()> {
    use std::io::Write as _;
    let path = metadata_path();
    let parent = path
        .parent()
        .context("container daemon metadata path has no parent")?;
    mj_core::config::create_owner_only_directory(parent)?;
    let temporary = parent.join(format!(".daemon.{}.tmp", std::process::id()));
    let body = serde_json::to_vec_pretty(metadata)?;
    let mut options = OpenOptions::new();
    options.write(true).create_new(true);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        options.mode(0o600);
    }
    let mut file = options
        .open(&temporary)
        .with_context(|| format!("create {}", temporary.display()))?;
    file.write_all(&body)?;
    file.sync_all()?;
    #[cfg(windows)]
    {
        // Windows does not replace an existing destination with rename.
        if let Err(error) = fs::remove_file(&path)
            && error.kind() != std::io::ErrorKind::NotFound
        {
            return Err(error)
                .with_context(|| format!("replace daemon metadata {}", path.display()));
        }
    }
    fs::rename(&temporary, &path)
        .with_context(|| format!("publish daemon metadata {}", path.display()))?;
    Ok(())
}

/// What a daemon reports about itself, or the legacy answer when an older
/// daemon cannot report at all.
async fn daemon_identity_or_legacy(metadata: &DaemonMetadata) -> DaemonIdentity {
    let observed = tokio::time::timeout(Duration::from_secs(2), async {
        let mut client = DaemonClient::connect(metadata.clone()).await.ok()?;
        request_daemon_identity(&mut client).await.ok()
    })
    .await
    .ok()
    .flatten();
    if let Some(mut identity) = observed {
        identity.placement = daemon_placement(metadata, Some(identity.placement));
        identity
    } else {
        DaemonIdentity {
            instance_id: String::new(),
            build_version: metadata.build_version.clone(),
            placement: legacy_placement(metadata.pid),
        }
    }
}

/// Where the configuration puts the daemon on this computer.
enum ConfiguredPlacement {
    /// On the host; `reason` says why when a container was asked for.
    Host {
        reason: Option<String>,
    },
    Container(Box<container::ContainerSpec>),
}

impl ConfiguredPlacement {
    /// The container's name, compared with the daemon's reported placement.
    fn container(&self) -> Option<&str> {
        match self {
            Self::Host { .. } => None,
            Self::Container(spec) => Some(&spec.name),
        }
    }
}

/// Resolve `[daemon]` to a placement. Both the launch and the decision to
/// keep or replace a running daemon ask this, so they cannot disagree about
/// where the daemon belongs.
async fn resolve_placement(daemon: &mj_core::config::DaemonConfig) -> Result<ConfiguredPlacement> {
    if daemon.runtime.engine().is_none() {
        return Ok(ConfiguredPlacement::Host { reason: None });
    }
    Ok(match container::placement(daemon).await? {
        container::Placement::Container(spec) => ConfiguredPlacement::Container(spec),
        container::Placement::Host { reason } => ConfiguredPlacement::Host {
            reason: Some(reason),
        },
    })
}

async fn load_daemon_config() -> Result<mj_core::config::DaemonConfig> {
    mj_core::runtime::spawn_blocking(|| {
        mj_core::config::DaemonConfig::load_placement(&mj_core::config::config_path())
    })
    .await
    .context("read daemon configuration task failed")?
}

/// Whether the daemon, as it describes itself, is this build.
///
/// The daemon reports the executable file time in its build identity, so a
/// host daemon is this build only when that file is this client's. A daemon in
/// a container runs the image's own `mj`, which the launch accepted only
/// because the image was built from this build's version and revision; its
/// file time is the image's, so version and revision decide there.
pub(crate) fn daemon_runs_this_build(identity: &DaemonIdentity) -> Result<Option<bool>> {
    let daemon =
        BuildIdentity::parse(&identity.build_version).context("parse daemon build version")?;
    let client = this_build();
    Ok(Some(if identity.placement.container().is_some() {
        daemon.same_source(client)
    } else {
        &daemon == client
    }))
}

/// Resolve launch prerequisites before releasing a healthy daemon. Retain placement
/// too: container image probing must not run again after handoff.
#[derive(Default)]
struct PreparedDaemonLaunch {
    placement: Option<(mj_core::config::DaemonConfig, ConfiguredPlacement)>,
    login_environment: Option<Option<mj_harness_install::login_environment::Environment>>,
}

impl PreparedDaemonLaunch {
    async fn resolve(
        &mut self,
        discover: impl FnOnce() -> Result<Option<mj_harness_install::login_environment::Environment>>
        + Send
        + 'static,
    ) -> Result<()> {
        if self.placement.is_none() {
            let daemon = load_daemon_config().await.unwrap_or_default();
            let placement = resolve_placement(&daemon).await?;
            self.placement = Some((daemon, placement));
        }
        if matches!(self.placement, Some((_, ConfiguredPlacement::Host { .. })))
            && self.login_environment.is_none()
        {
            self.login_environment = Some(
                mj_core::runtime::spawn_blocking(discover)
                    .await
                    .context("prepare host daemon login environment task failed")??,
            );
        }
        Ok(())
    }
}

/// Detect both session markers and workers whose children cleared them.
fn client_in_session() -> bool {
    session_indicators(
        std::env::var_os("MJ_SESSION_ID").is_some(),
        std::env::var_os("MJ_SESSION_BASH_ENV").is_some(),
        || mj_core::daemon_ancestry::worker_ancestor(std::process::id()).is_some(),
    )
}

fn session_indicators(id: bool, bash_env: bool, worker: impl FnOnce() -> bool) -> bool {
    id || bash_env || worker()
}

/// Restore the account environment beneath a session's profile and shell overlay.
fn host_daemon_login_environment()
-> Result<Option<mj_harness_install::login_environment::Environment>> {
    let markers = std::env::var_os("MJ_SESSION_ID").is_some()
        || std::env::var_os("MJ_SESSION_BASH_ENV").is_some();
    let isolated =
        std::env::var_os("MJ_CONFIG_DIR").is_some() || std::env::var_os("MJ_DATA_DIR").is_some();
    if restore_daemon_login(markers, isolated, client_in_session) {
        return mj_harness_install::login_environment::discover()
            .map(Some)
            .context("restore account login environment for the daemon");
    }
    Ok(None)
}

fn restore_daemon_login(markers: bool, isolated: bool, in_session: impl FnOnce() -> bool) -> bool {
    markers || (!isolated && in_session())
}

fn configure_host_daemon_environment(
    command: &mut std::process::Command,
    login_environment: Option<mj_harness_install::login_environment::Environment>,
) -> Result<()> {
    if let Some(mut environment) = login_environment {
        for name in ["MJ_CONFIG_DIR", "MJ_DATA_DIR", "MJ_INSTANCE"] {
            // Absence is significant too: a login script must not redirect the
            // instance selected by this client.
            environment.remove(name);
        }
        command.env_clear().envs(environment);
    }
    // Resolve against the client's cwd before the child changes directory.
    // ConfigLayout/DataLayout own override and named-instance precedence.
    command.env(
        "MJ_CONFIG_DIR",
        std::path::absolute(ConfigLayout::current().root())?,
    );
    let data = std::path::absolute(DataLayout::current().root())?;
    command.env("MJ_DATA_DIR", &data);
    if let Some(instance) = std::env::var_os("MJ_INSTANCE") {
        command.env("MJ_INSTANCE", instance);
    }
    command.current_dir(data);
    Ok(())
}

/// Start `mj daemon-run` where `[daemon] runtime` says: a detached process on
/// this computer, or a process in this instance's daemon container. Either way
/// the caller follows the launched process until the daemon answers.
async fn launch_daemon(
    log_path: &Path,
    prior_unpublished: Option<&ContainerDaemonRecord>,
    prepared: &mut PreparedDaemonLaunch,
    launch_id: Option<&str>,
) -> Result<LaunchedDaemon> {
    retire_legacy_node();
    // An unreadable file is the daemon's to report: it refuses to start and
    // says why, which is the answer this launch then shows.
    prepared.resolve(host_daemon_login_environment).await?;
    let (daemon, placement) = prepared
        .placement
        .take()
        .expect("launch placement prepared");
    match placement {
        ConfiguredPlacement::Host { reason: None } => {}
        ConfiguredPlacement::Host {
            reason: Some(reason),
        } => startup_notice(format!(
            "Settings run the Mjolnir daemon in {}, but {reason}. It runs on this computer \
             instead.",
            daemon.runtime.engine().unwrap_or("a container")
        )),
        ConfiguredPlacement::Container(spec) => {
            let launched = container::launch(&spec, prior_unpublished).await?;
            tracing::info!(
                container = %launched.container_name,
                port = launched.metadata.address.port(),
                "launched the daemon in its container"
            );
            return Ok(LaunchedDaemon {
                pid: 0,
                log_offset: 0,
                container: Some(launched),
                service_unit: None,
                service_pid_unknown: false,
                started_at: None,
                prior_daemon_logs: HashSet::new(),
                launch_id: None,
            });
        }
    }
    if let Some(prior) = prior_unpublished {
        clear_container_owner(prior)?;
    }
    let launch_id = launch_id
        .context("host launch has no admission lock")?
        .to_owned();
    let login_environment = prepared
        .login_environment
        .as_ref()
        .expect("host environment prepared")
        .clone();
    mj_core::runtime::spawn_blocking({
        let log_path = log_path.to_path_buf();
        move || -> Result<LaunchedDaemon> {
            let started_at = chrono::Utc::now();
            let prior_daemon_logs = log_path
                .parent()
                .map(mj_client::logging::existing_daemon_log_names)
                .unwrap_or_default();
            // Everything the daemon writes from here on belongs to this launch.
            let log_offset = fs::metadata(&log_path)
                .map(|metadata| metadata.len())
                .unwrap_or(0);
            #[cfg(target_os = "linux")]
            let in_session = client_in_session();
            #[cfg(target_os = "linux")]
            let service = in_session
                .then(|| daemon_scope_launcher(login_environment.as_ref()))
                .flatten();
            #[cfg(target_os = "linux")]
            let service = scope_with_live_manager(login_environment.as_ref(), service);
            #[cfg(target_os = "linux")]
            let scope = if in_session {
                service.clone()
            } else {
                scope_with_live_manager(
                    login_environment.as_ref(),
                    daemon_scope_launcher(login_environment.as_ref()),
                )
            };
            #[cfg(not(target_os = "linux"))]
            let scope = None;
            #[cfg(target_os = "linux")]
            let oom_support = scope
                .as_ref()
                .map(|(run, runtime)| {
                    systemd_oom_support(
                        run,
                        &service_environment(login_environment.as_ref(), runtime),
                    )
                })
                .unwrap_or_default();
            #[cfg(not(target_os = "linux"))]
            let oom_support = SystemdOomSupport::default();
            let mut command = host_daemon_command_with_scope(
                login_environment.clone(),
                scope,
                oom_support,
                Some(&launch_id),
            )?;
            strip_launcher_environment(&mut command);
            #[cfg(target_os = "linux")]
            let launched = if let Some((systemd_run, runtime_dir)) = service {
                let outcome = launch_waiter_service(
                    &command,
                    login_environment.as_ref(),
                    &systemd_run,
                    &runtime_dir,
                    &log_path,
                    oom_support.service,
                    Some(&DataLayout::current().daemon_launch_waiter_lock(&launch_id)),
                )?;
                let observation = match &outcome {
                    WaiterServiceOutcome::Accepted { .. } => {
                        mj_core::daemon_launch::ServiceOutcome::Accepted
                    }
                    WaiterServiceOutcome::Unknown { .. } => {
                        mj_core::daemon_launch::ServiceOutcome::Unknown
                    }
                    WaiterServiceOutcome::Rejected { .. } => {
                        mj_core::daemon_launch::ServiceOutcome::Rejected
                    }
                };
                match mj_core::daemon_launch::launch_after_service(observation) {
                    mj_core::daemon_launch::LaunchDecision::WaitForService => match outcome {
                        WaiterServiceOutcome::Accepted {
                            pid,
                            unit,
                            environment,
                        } => (
                            pid.unwrap_or(0),
                            Some((unit, runtime_dir, environment)),
                            pid.is_none(),
                        ),
                        WaiterServiceOutcome::Unknown { unit, environment } => {
                            (0, Some((unit, runtime_dir, environment)), true)
                        }
                        WaiterServiceOutcome::Rejected { .. } => {
                            unreachable!("rejected service has no unit")
                        }
                    },
                    mj_core::daemon_launch::LaunchDecision::StartDetached => {
                        if let WaiterServiceOutcome::Rejected { reason } = outcome {
                            tracing::debug!(%reason, "using detached launch after rejection");
                        }
                        let scope = daemon_scope_launcher(login_environment.as_ref());
                        let mut fallback =
                            build_detached_fallback_command(login_environment, scope, &launch_id)?;
                        (
                            mj_core::subprocess::spawn_detached(&mut fallback, &log_path)?,
                            None,
                            false,
                        )
                    }
                }
            } else {
                (
                    mj_core::subprocess::spawn_detached(&mut command, &log_path)?,
                    None,
                    false,
                )
            };
            #[cfg(not(target_os = "linux"))]
            let launched = (
                mj_core::subprocess::spawn_detached(&mut command, &log_path)?,
                None,
                false,
            );
            Ok(LaunchedDaemon {
                pid: launched.0,
                log_offset,
                container: None,
                service_unit: launched.1,
                service_pid_unknown: launched.2,
                started_at: Some(started_at),
                prior_daemon_logs,
                launch_id: Some(launch_id),
            })
        }
    })
    .await
    .context("spawn daemon task failed")?
}

#[cfg(target_os = "linux")]
fn build_detached_fallback_command(
    login_environment: Option<mj_harness_install::login_environment::Environment>,
    scope: Option<(PathBuf, PathBuf)>,
    launch_id: &str,
) -> Result<std::process::Command> {
    let scope = scope_with_live_manager(login_environment.as_ref(), scope);
    let oom_support = scope
        .as_ref()
        .map(|(run, runtime)| {
            systemd_oom_support(
                run,
                &service_environment(login_environment.as_ref(), runtime),
            )
        })
        .unwrap_or_default();
    let mut command =
        host_daemon_command_with_scope(login_environment, scope, oom_support, Some(launch_id))?;
    strip_launcher_environment(&mut command);
    Ok(command)
}

fn strip_launcher_environment(command: &mut std::process::Command) {
    // These belong to the invoking client or a container launcher, not the
    // persistent host daemon, which chooses its own endpoint and token.
    for name in [
        DEV_RESTART_STALE_DAEMON_ENV,
        "MJ_UPGRADE_RESUME_FILE",
        DAEMON_CONTAINER_ENV,
        "MJ_DAEMON_LISTEN",
        "MJ_DAEMON_TOKEN",
    ] {
        command.env_remove(name);
    }
}

#[cfg(all(test, any(target_os = "linux", target_os = "macos")))]
fn host_daemon_command(
    login_environment: Option<mj_harness_install::login_environment::Environment>,
) -> Result<std::process::Command> {
    #[cfg(target_os = "linux")]
    let scope = daemon_scope_launcher(login_environment.as_ref());
    #[cfg(not(target_os = "linux"))]
    let scope = None;
    host_daemon_command_with_scope(login_environment, scope, SystemdOomSupport::default(), None)
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
struct SystemdOomSupport {
    #[cfg(target_os = "linux")]
    scope: bool,
    #[cfg(target_os = "linux")]
    service: bool,
}

fn host_daemon_command_with_scope(
    login_environment: Option<mj_harness_install::login_environment::Environment>,
    scope: Option<(PathBuf, PathBuf)>,
    oom_support: SystemdOomSupport,
    launch_id: Option<&str>,
) -> Result<std::process::Command> {
    use std::process::Command;

    #[cfg(not(target_os = "linux"))]
    let _ = (scope, oom_support);
    let executable = daemon_launch_executable()?;
    let exit_dir = std::path::absolute(DataLayout::current().daemon_exits_dir())?;
    let mut command = Command::new(&executable);
    command
        .args(["daemon-wait-exit", "--exit-dir"])
        .arg(exit_dir);
    if let Some(id) = launch_id {
        command.arg("--launch-id").arg(id);
    }
    command.arg("--");
    #[cfg(unix)]
    std::os::unix::process::CommandExt::arg0(&mut command, "mj");

    configure_host_daemon_environment(&mut command, login_environment)?;
    for name in [
        "MJ_SESSION_ID",
        "MJ_SESSION_BASH_ENV",
        mj_core::worker_launch::SESSION_NITRO_MBX_ENV,
        mj_core::worker_launch::SESSION_GIT_CONFIG_INCLUDE_PATH,
        mj_core::worker_launch::SESSION_MANAGED_SUBAGENT_ENV,
        mj_core::worker_launch::SESSION_RAW_LAUNCH_RECORD_ENV,
        mj_core::worker_launch::SESSION_MESSAGE_MCP_ENV,
        mj_core::worker_launch::SESSION_PROJECT_TOOLS_ROOTS,
    ] {
        command.env_remove(name);
    }

    #[cfg(target_os = "linux")]
    if let Some((systemd_run, runtime_dir)) = scope {
        // Keep the waiter outside the scope so it can record a scope-level kill.
        // Resolve PATH before the launcher changes into the daemon data directory.
        let instance = mj_core::config::instance_name().unwrap_or_else(|| "default".to_owned());
        command
            .arg(std::path::absolute(systemd_run)?)
            .args(["--user", "--scope", "--quiet", "--collect"])
            .arg(format!("--description=Mjolnir daemon ({instance})"));
        if oom_support.scope {
            command.args(["-p", "OOMPolicy=continue"]);
        }
        command
            .args(["--", "/proc/self/exe", "daemon-run"])
            .env("XDG_RUNTIME_DIR", &runtime_dir)
            .env(
                "DBUS_SESSION_BUS_ADDRESS",
                format!("unix:path={}/bus", runtime_dir.display()),
            );
        return Ok(command);
    }

    command.arg(executable).arg("daemon-run");
    Ok(command)
}

#[cfg(target_os = "linux")]
fn daemon_scope_launcher(
    login_environment: Option<&mj_harness_install::login_environment::Environment>,
) -> Option<(PathBuf, PathBuf)> {
    // SAFETY: geteuid only reads the caller's effective user ID.
    let uid = unsafe { libc::geteuid() };
    let user = mj_harness_install::login_environment::account_name().ok()?;
    daemon_scope_launcher_at(
        login_environment,
        uid,
        &user,
        Path::new("/var/lib/systemd/linger"),
    )
}

#[cfg(target_os = "linux")]
fn daemon_scope_launcher_at(
    login_environment: Option<&mj_harness_install::login_environment::Environment>,
    uid: u32,
    user: &str,
    linger_dir: &Path,
) -> Option<(PathBuf, PathBuf)> {
    // Check the environment systemd-run will receive, including when a session
    // client restores the account's login environment.
    let variable = |name| match login_environment {
        Some(environment) => environment.get(name).map(std::ffi::OsString::from),
        None => std::env::var_os(name),
    };
    // A restored login environment can omit the runtime directory PAM assigns.
    let runtime_dir = variable("XDG_RUNTIME_DIR")
        .map(PathBuf::from)
        .unwrap_or_else(|| PathBuf::from(format!("/run/user/{uid}")));
    if !runtime_dir.join("systemd/private").exists() {
        return None;
    }
    // Use a separate unit even inside the user manager: the caller's unit can
    // stop independently, taking an inherited daemon and its workers with it.
    let systemd_run = mj_harness_install::program_path::find_executable_on_path(
        "systemd-run",
        variable("PATH").as_deref(),
    )?;
    // logind stops the user manager at logout without lingering. Keep the
    // detached daemon and its bare workers in their original cgroup then.
    // logind C-escapes account names for linger filenames. Check names that
    // appear verbatim there so an escaped filename cannot match another user.
    if !user
        .bytes()
        .all(|byte| (b' '..=b'~').contains(&byte) && !matches!(byte, b'/' | b'\\' | b'\'' | b'"'))
        || !linger_dir.join(user).is_file()
    {
        return None;
    }
    Some((systemd_run, runtime_dir))
}

type ServiceEnvironment = std::collections::BTreeMap<std::ffi::OsString, std::ffi::OsString>;

#[cfg(target_os = "linux")]
fn scope_with_live_manager(
    login_environment: Option<&mj_harness_install::login_environment::Environment>,
    scope: Option<(PathBuf, PathBuf)>,
) -> Option<(PathBuf, PathBuf)> {
    scope.filter(|(_, runtime)| {
        let environment = service_environment(login_environment, runtime);
        match probe_user_manager(&environment) {
            Ok(()) => true,
            Err(error) => {
                tracing::warn!(%error, "user manager is unreachable; launching the daemon detached");
                false
            }
        }
    })
}

#[cfg(target_os = "linux")]
fn service_environment(
    login_environment: Option<&mj_harness_install::login_environment::Environment>,
    runtime_dir: &Path,
) -> ServiceEnvironment {
    let mut environment: ServiceEnvironment = match login_environment {
        Some(login) => login.iter().map(|(k, v)| (k.into(), v.into())).collect(),
        None => std::env::vars_os().collect(),
    };
    environment.insert("XDG_RUNTIME_DIR".into(), runtime_dir.as_os_str().to_owned());
    environment.insert(
        "DBUS_SESSION_BUS_ADDRESS".into(),
        format!("unix:path={}/bus", runtime_dir.display()).into(),
    );
    environment
}

#[cfg(target_os = "linux")]
fn service_control_environment(environment: &ServiceEnvironment) -> ServiceEnvironment {
    // Only the bus address and account lookup context are needed after launch.
    // Do not retain unrelated login credentials in the launch state.
    [
        "PATH",
        "HOME",
        "USER",
        "LOGNAME",
        "XDG_RUNTIME_DIR",
        "DBUS_SESSION_BUS_ADDRESS",
    ]
    .into_iter()
    .filter_map(|name| {
        environment
            .get(std::ffi::OsStr::new(name))
            .map(|value| (name.into(), value.clone()))
    })
    .collect()
}

/// `systemd-run` waits for the transient unit's start job, so a slow user
/// manager can hold the client here. A launch that exceeds this bound is
/// ambiguous, not failed: systemd may still have accepted the unit.
#[cfg(target_os = "linux")]
const SYSTEMD_START_TIMEOUT: Duration = Duration::from_secs(10);
/// Service queries and the manager probe answer quickly or not at all. They
/// must not wait forever on a hung user bus.
#[cfg(target_os = "linux")]
const SYSTEMD_QUERY_TIMEOUT: Duration = Duration::from_secs(2);

/// Output of a bounded systemd client command. `status` is `None` when the
/// command outlived its deadline and was killed.
#[cfg(target_os = "linux")]
struct BoundedOutput {
    status: Option<std::process::ExitStatus>,
    stdout: Vec<u8>,
    stderr: Vec<u8>,
}

/// Run a short-lived systemd client command, draining both output pipes while
/// it runs and killing its process group when `timeout` elapses.
///
/// `stdin` is closed immediately: these commands never read input, and a child
/// that blocks while output fills one pipe cannot make the parent wait on it.
#[cfg(target_os = "linux")]
fn run_bounded(command: &mut std::process::Command, timeout: Duration) -> Result<BoundedOutput> {
    use std::io::Read;
    use std::os::unix::process::CommandExt;
    use std::process::Stdio;

    fn join_drain(
        handle: std::thread::JoinHandle<std::io::Result<Vec<u8>>>,
        stream: &str,
    ) -> Result<Vec<u8>> {
        match handle.join() {
            Ok(Ok(bytes)) => Ok(bytes),
            Ok(Err(error)) => Err(error).with_context(|| format!("read systemd command {stream}")),
            Err(panic) => Err(anyhow!(
                "systemd command {stream} reader panicked: {panic:?}"
            )),
        }
    }

    command
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .process_group(0);
    let mut child = mj_core::subprocess::spawn_child(command).context("spawn systemd command")?;
    let group = mj_core::subprocess::ProcessGroupGuard::new(Some(child.id()));
    let stdout = child
        .stdout
        .take()
        .context("systemd command stdout is missing")?;
    let stderr = child
        .stderr
        .take()
        .context("systemd command stderr is missing")?;
    let stdout = std::thread::spawn(move || {
        let mut reader = stdout;
        let mut bytes = Vec::new();
        reader.read_to_end(&mut bytes).map(|_| bytes)
    });
    let stderr = std::thread::spawn(move || {
        let mut reader = stderr;
        let mut bytes = Vec::new();
        reader.read_to_end(&mut bytes).map(|_| bytes)
    });
    let deadline = Instant::now() + timeout;
    let status = loop {
        match child.try_wait() {
            Ok(Some(status)) => break Some(status),
            Ok(None) if Instant::now() >= deadline => {
                group.kill();
                break None;
            }
            Ok(None) => std::thread::sleep(Duration::from_millis(20)),
            Err(error) => {
                group.kill();
                let reap = child.wait();
                // The killed child closes its pipes, so the readers finish and
                // report their own failures instead of being left behind.
                let _ = join_drain(stdout, "stdout");
                let _ = join_drain(stderr, "stderr");
                return Err(match reap {
                    Ok(_) => anyhow!("wait for systemd command: {error}"),
                    Err(reap) => anyhow!("wait for systemd command: {error}; reap: {reap}"),
                });
            }
        }
    };
    if status.is_none() {
        child.wait().context("reap timed out systemd command")?;
    }
    // A client may exit while a descendant still holds an output pipe.
    drop(group);
    Ok(BoundedOutput {
        status,
        stdout: join_drain(stdout, "stdout")?,
        stderr: join_drain(stderr, "stderr")?,
    })
}

#[cfg(target_os = "linux")]
fn probe_user_manager(environment: &ServiceEnvironment) -> std::result::Result<(), String> {
    probe_user_manager_with_timeout(environment, SYSTEMD_QUERY_TIMEOUT)
}

#[cfg(target_os = "linux")]
fn probe_user_manager_with_timeout(
    environment: &ServiceEnvironment,
    timeout: Duration,
) -> std::result::Result<(), String> {
    let mut command = std::process::Command::new("systemctl");
    command
        .env_clear()
        .envs(environment)
        .args(["--user", "show-environment"]);
    match run_bounded(&mut command, timeout) {
        Ok(output) => match output.status {
            Some(status) if status.success() => Ok(()),
            Some(status) => Err(format!("user manager probe exited {status}")),
            // Bound only the live bus probe; daemon startup has its own
            // readiness wait.
            None => Err("user manager probe timed out".into()),
        },
        Err(error) => Err(format!("start user manager probe: {error}")),
    }
}

#[cfg(target_os = "linux")]
fn systemd_oom_support(systemd_run: &Path, environment: &ServiceEnvironment) -> SystemdOomSupport {
    let detect = || -> Result<SystemdOomSupport> {
        let mut manager = std::process::Command::new("systemctl");
        manager.env_clear().envs(environment).args([
            "--user",
            "show",
            "--property=Version",
            "--value",
        ]);
        let mut client = std::process::Command::new(systemd_run);
        client.env_clear().envs(environment).arg("--version");
        let manager_version =
            systemd_version(&mut manager, false).context("read user manager version")?;
        let client_version =
            systemd_version(&mut client, true).context("read systemd-run version")?;
        let version = manager_version.min(client_version);
        Ok(SystemdOomSupport {
            // OOMPolicy was added to services in v243 and scopes in v253.
            service: version >= 243,
            scope: version >= 253,
        })
    };
    match detect() {
        Ok(support) => support,
        Err(error) => {
            tracing::warn!(error = %format!("{error:#}"), "cannot determine systemd versions; daemon units omit OOMPolicy=continue");
            SystemdOomSupport::default()
        }
    }
}

#[cfg(target_os = "linux")]
fn systemd_version(command: &mut std::process::Command, client: bool) -> Result<u32> {
    let output = run_bounded(command, SYSTEMD_QUERY_TIMEOUT)?;
    let status = output
        .status
        .ok_or_else(|| anyhow!("systemd version query timed out"))?;
    if !status.success() {
        return Err(anyhow!("systemd version query exited {status}"));
    }
    let text = std::str::from_utf8(&output.stdout).context("systemd version is not UTF-8")?;
    let text = if client {
        text.strip_prefix("systemd ")
            .context("unexpected systemd-run version")?
    } else {
        text
    };
    let digits: String = text
        .trim_start()
        .chars()
        .take_while(char::is_ascii_digit)
        .collect();
    digits.parse().context("unrecognized systemd version")
}

#[cfg(target_os = "linux")]
fn prepare_daemon_log(path: &Path) -> Result<()> {
    use std::os::unix::fs::OpenOptionsExt;
    if let Some(parent) = path.parent() {
        fs::create_dir_all(parent)?;
    }
    let file = OpenOptions::new()
        .create(true)
        .append(true)
        .mode(0o600)
        .open(path)
        .with_context(|| format!("open daemon log {}", path.display()))?;
    use std::os::unix::fs::PermissionsExt;
    let permissions = file.metadata()?.permissions();
    if permissions.mode() & 0o077 != 0 {
        file.set_permissions(fs::Permissions::from_mode(permissions.mode() & !0o077))
            .with_context(|| format!("restrict daemon log permissions {}", path.display()))?;
    }
    Ok(())
}

#[cfg(target_os = "linux")]
#[derive(Debug)]
enum WaiterServiceOutcome {
    Accepted {
        unit: String,
        pid: Option<u32>,
        environment: ServiceEnvironment,
    },
    Rejected {
        reason: String,
    },
    Unknown {
        unit: String,
        environment: ServiceEnvironment,
    },
}

#[cfg(target_os = "linux")]
fn waiter_launch_is_unclaimed(path: &Path) -> bool {
    let Ok(file) = OpenOptions::new().read(true).write(true).open(path) else {
        return false;
    };
    if file.try_lock().is_err() {
        return false;
    }
    let unclaimed = file.metadata().is_ok_and(|metadata| metadata.len() == 0);
    let _ = file.unlock();
    unclaimed
}

#[cfg(target_os = "linux")]
struct WaiterServiceSettings {
    oom_policy: bool,
    timeouts: (Duration, Duration),
}

#[cfg(target_os = "linux")]
fn launch_waiter_service(
    waiter: &std::process::Command,
    login_environment: Option<&mj_harness_install::login_environment::Environment>,
    systemd_run: &Path,
    runtime_dir: &Path,
    log_path: &Path,
    oom_policy: bool,
    waiter_lock: Option<&Path>,
) -> Result<WaiterServiceOutcome> {
    launch_waiter_service_with_timeouts(
        waiter,
        login_environment,
        systemd_run,
        runtime_dir,
        log_path,
        WaiterServiceSettings {
            oom_policy,
            timeouts: (SYSTEMD_START_TIMEOUT, SYSTEMD_QUERY_TIMEOUT),
        },
        waiter_lock,
    )
}

#[cfg(target_os = "linux")]
fn launch_waiter_service_with_timeouts(
    waiter: &std::process::Command,
    login_environment: Option<&mj_harness_install::login_environment::Environment>,
    systemd_run: &Path,
    runtime_dir: &Path,
    log_path: &Path,
    settings: WaiterServiceSettings,
    waiter_lock: Option<&Path>,
) -> Result<WaiterServiceOutcome> {
    use std::ffi::OsString;
    use std::process::Command;
    let (start_timeout, query_timeout) = settings.timeouts;

    let mut environment = service_environment(login_environment, runtime_dir);
    let mut removed = Vec::new();
    for (name, value) in waiter.get_envs() {
        if let Some(value) = value {
            environment.insert(name.to_owned(), value.to_owned());
        } else {
            environment.remove(name);
            removed.push(name.to_owned());
        }
    }
    for name in ["XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS"] {
        removed.retain(|removed_name| removed_name != std::ffi::OsStr::new(name));
    }
    environment.insert("XDG_RUNTIME_DIR".into(), runtime_dir.as_os_str().to_owned());
    environment.insert(
        "DBUS_SESSION_BUS_ADDRESS".into(),
        format!("unix:path={}/bus", runtime_dir.display()).into(),
    );
    if !environment.contains_key(std::ffi::OsStr::new("MJ_INSTANCE")) {
        removed.push("MJ_INSTANCE".into());
    }
    let unit = format!("mj-daemon-{}", random_token()?);
    tracing::info!(unit, "launching daemon waiter service");
    let instance = mj_core::config::instance_name().unwrap_or_else(|| "default".to_owned());
    let mut command = Command::new(systemd_run);
    command.env_clear().envs(&environment);
    command
        .args(["--user", "--collect", "--quiet"])
        .arg(format!("--unit={unit}"))
        .arg(format!("--description=Mjolnir daemon waiter ({instance})"))
        .args(["-p", "KillMode=process", "-p", "Type=exec"]);
    if settings.oom_policy {
        command.args(["-p", "OOMPolicy=continue"]);
    }
    // The service also receives the user manager's environment. Pass values
    // only via our environment, never in world-readable process arguments.
    for name in environment.keys() {
        let mut arg = OsString::from("--setenv=");
        arg.push(name);
        command.arg(arg);
    }
    for name in removed {
        let mut property = OsString::from("UnsetEnvironment=");
        property.push(name);
        command.arg("-p").arg(property);
    }
    let directory = waiter
        .get_current_dir()
        .context("daemon waiter has no working directory")?;
    let mut directory_arg = OsString::from("--working-directory=");
    directory_arg.push(directory);
    command.arg(directory_arg);
    let log_path = std::path::absolute(log_path)?;
    for name in ["StandardOutput=append:", "StandardError=append:"] {
        let mut property = OsString::from(name);
        property.push(&log_path);
        command.arg("-p").arg(property);
    }
    command
        .arg("--")
        .arg(format!("/proc/{}/exe", std::process::id()));
    let mut added_environment = false;
    for arg in waiter.get_args() {
        if arg == "--" && !added_environment {
            // A user service also inherits the manager's environment. Give the
            // waiter the complete set of names authorized for its child.
            command.arg("--clean-environment");
            for name in environment.keys() {
                let mut arg = OsString::from("--keep-env=");
                arg.push(escape_systemd_argument(name));
                command.arg(arg);
            }
            added_environment = true;
        }
        command.arg(escape_systemd_argument(arg));
    }
    prepare_daemon_log(&log_path)?;
    let result = run_bounded(&mut command, start_timeout)?;
    if result.status.is_none() {
        tracing::warn!(
            timeout = ?start_timeout,
            "daemon waiter service start timed out"
        );
        return Ok(WaiterServiceOutcome::Unknown {
            unit,
            environment: service_control_environment(&environment),
        });
    }
    if !result.status.is_some_and(|status| status.success()) {
        let state = query_service_state_with_timeout(&environment, &unit, query_timeout);
        if let Err(reason) = &state {
            // A bus outage can hide a live accepted unit. The instance lock
            // selects one owner, and the daemon reports unsafe worker ancestry.
            tracing::warn!(%reason, stderr = %String::from_utf8_lossy(&result.stderr), "user manager could not be reached; waiting for daemon");
            return Ok(WaiterServiceOutcome::Unknown {
                unit,
                environment: service_control_environment(&environment),
            });
        }
        if matches!(state, Ok(Some(false))) && waiter_lock.is_none_or(waiter_launch_is_unclaimed) {
            let reason = String::from_utf8_lossy(&result.stderr).into_owned();
            tracing::warn!(%reason, "daemon waiter service was not accepted; trying detached launch");
            return Ok(WaiterServiceOutcome::Rejected { reason });
        }
        if matches!(state, Ok(Some(false))) {
            tracing::warn!(
                unit,
                "daemon waiter service already claimed or cannot verify its launch; waiting for its outcome"
            );
        }
        // A failed or ambiguous acknowledgement cannot prove that
        // systemd did not accept the launch. Keep waiting without racing an
        // adopted waiter.
        tracing::warn!(stderr = %String::from_utf8_lossy(&result.stderr), "daemon waiter service start was ambiguous; waiting for the instance owner");
        return Ok(WaiterServiceOutcome::Unknown {
            unit,
            environment: service_control_environment(&environment),
        });
    }
    let mut query = Command::new("systemctl");
    query
        .env_clear()
        .envs(&environment)
        .args(["--user", "show", "--value", "--property=MainPID"])
        .arg(&unit);
    let pid = match run_bounded(&mut query, query_timeout) {
        Ok(output) if output.status.is_some_and(|status| status.success()) => {
            let value = String::from_utf8_lossy(&output.stdout);
            match value.trim().parse() {
                Ok(pid) => Some(pid),
                Err(error) => {
                    tracing::warn!(%error, value = %value.trim(), "invalid daemon waiter MainPID");
                    None
                }
            }
        }
        Ok(output) if output.status.is_none() => {
            tracing::warn!("could not query daemon waiter MainPID: timed out");
            None
        }
        Ok(output) => {
            tracing::warn!(stderr = %String::from_utf8_lossy(&output.stderr), "could not query daemon waiter MainPID");
            None
        }
        Err(error) => {
            tracing::warn!(%error, "could not query daemon waiter MainPID");
            None
        }
    };
    Ok(WaiterServiceOutcome::Accepted {
        pid,
        unit,
        environment: service_control_environment(&environment),
    })
}

#[cfg(target_os = "linux")]
fn query_service_state(
    environment: &ServiceEnvironment,
    unit: &str,
) -> std::result::Result<Option<bool>, String> {
    query_service_state_with_timeout(environment, unit, SYSTEMD_QUERY_TIMEOUT)
}

#[cfg(target_os = "linux")]
fn query_service_state_with_timeout(
    environment: &ServiceEnvironment,
    unit: &str,
    timeout: Duration,
) -> std::result::Result<Option<bool>, String> {
    let mut query = std::process::Command::new("systemctl");
    query
        .env_clear()
        .envs(environment)
        // systemctl's connection errors are parsed below; keep them stable.
        .env("LC_ALL", "C")
        .args(["--user", "show", "--property=LoadState,ActiveState,Job"])
        .arg(unit);
    let output = match run_bounded(&mut query, timeout) {
        Ok(output) if output.status.is_some_and(|status| status.success()) => output,
        Ok(output) if output.status.is_none() => {
            // A stalled query proves neither acceptance nor absence. Report
            // unknown so callers keep the launch's ambiguity decision.
            tracing::warn!("could not query daemon waiter service state: timed out");
            return Ok(None);
        }
        Ok(output) => {
            let stderr = String::from_utf8_lossy(&output.stderr);
            tracing::warn!(%stderr, "could not query daemon waiter service state");
            if stderr.trim_start().starts_with("Failed to connect to") && stderr.contains("bus") {
                return Err(stderr.trim().to_owned());
            }
            return match probe_user_manager(environment) {
                Ok(()) => Ok(None),
                Err(reason) => Err(format!(
                    "{reason}; systemctl: {}",
                    String::from_utf8_lossy(&output.stderr).trim()
                )),
            };
        }
        Err(error) => {
            tracing::warn!(%error, "could not query daemon waiter service state");
            return Ok(None);
        }
    };
    let Ok(text) = std::str::from_utf8(&output.stdout) else {
        return Ok(None);
    };
    let mut load = None;
    let mut active = None;
    let mut job = None;
    for line in text.lines() {
        if let Some((name, value)) = line.split_once('=') {
            match name {
                "LoadState" => load = Some(value),
                "ActiveState" => active = Some(value),
                "Job" => job = Some(value),
                _ => {}
            }
        }
    }
    let (Some(load), Some(active), Some(job)) = (load, active, job) else {
        return Ok(None);
    };
    let pending = !job.is_empty() && job != "0" && job != "0 /";
    if pending {
        return Ok(Some(true));
    }
    Ok(match (load, active) {
        ("not-found", _) => Some(false),
        ("loaded", "inactive" | "failed") => Some(false),
        ("loaded", "activating" | "active" | "reloading") => Some(true),
        _ => None,
    })
}

#[cfg(target_os = "linux")]
fn escape_systemd_argument(argument: &std::ffi::OsStr) -> std::ffi::OsString {
    use std::os::unix::ffi::{OsStrExt, OsStringExt};
    let mut escaped = Vec::with_capacity(argument.len());
    for &byte in argument.as_bytes() {
        escaped.push(byte);
        if matches!(byte, b'$' | b'%') {
            escaped.push(byte);
        }
    }
    std::ffi::OsString::from_vec(escaped)
}

/// Releases 2.66.0 through 2.70.x started an `mj node` beside every host
/// daemon. That node exits when it loses its daemon and finds no
/// `node-endpoint.json`, so removing the file here, after the old daemon is
/// gone and before its replacement starts, retires it. Delete this once no
/// supported upgrade starts from those releases.
fn retire_legacy_node() {
    let layout = DataLayout::current();
    let data = layout.root();
    for name in ["node-endpoint.json", "node-id", "node.lock"] {
        match fs::remove_file(data.join(name)) {
            Ok(()) => {}
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => {}
            Err(error) => {
                tracing::warn!(%error, file = name, "could not remove a file of the retired node");
            }
        }
    }
}

fn random_token() -> Result<String> {
    let mut bytes = [0u8; 32];
    getrandom::fill(&mut bytes)
        .map_err(|error| anyhow::anyhow!("generate the daemon token: {error}"))?;
    Ok(mj_core::hex::lower_hex(bytes))
}

async fn check_store_readiness() -> Result<()> {
    mj_core::runtime::spawn_blocking(mj_controller::database::check_read_compatibility)
        .await
        .context("check database readiness task failed")?
}

async fn ping_daemon(client: &mut DaemonClient) -> Result<()> {
    let reply = client.request_single(DaemonAction::Ping).await?;
    ensure!(
        matches!(reply, DaemonReply::Pong),
        "unexpected startup reply {reply:?}"
    );
    Ok(())
}

/// Wait for the viewer readiness publication over the terminal HTTP API.
#[cfg(all(test, unix))]
pub async fn wait_for_web_access(
    client: &mj_client::http::HttpDaemonClient,
) -> Result<mj_client::web::WebViewerAccess> {
    wait_for_web_access_with_timeout(client, START_TIMEOUT).await
}

#[cfg(all(test, unix))]
async fn wait_for_web_access_with_timeout(
    client: &mj_client::http::HttpDaemonClient,
    timeout: Duration,
) -> Result<mj_client::web::WebViewerAccess> {
    tokio::time::timeout(timeout, async {
        loop {
            match client.web_access().await? {
                access @ mj_client::web::WebViewerAccess::Ready { .. } => return Ok(access),
                mj_client::web::WebViewerAccess::Starting => tokio::time::sleep(RETRY_DELAY).await,
                mj_client::web::WebViewerAccess::Failed { message, .. } => {
                    bail!("the web viewer failed to start: {message}");
                }
                mj_client::web::WebViewerAccess::Unavailable(reason) => {
                    bail!("the web viewer is unavailable: {reason}");
                }
            }
        }
    })
    .await
    .context("timed out waiting for the web viewer to become ready")?
}

/// How the running daemon's build stands against this client's.
#[derive(Debug, Clone, Copy)]
struct DaemonBuild {
    /// The release versions alone, for the steps that apply only across
    /// releases: replacing an older release before connecting to it, and an
    /// attached client's re-execution into an upgraded release.
    release: std::cmp::Ordering,
    /// The full order: release, then commit time, then executable time.
    order: DaemonBuildOrder,
}

impl DaemonBuild {
    fn daemon_is_newer(self) -> bool {
        self.order == DaemonBuildOrder::Newer
    }
}

/// The one place a client decides whether the running daemon is newer than
/// itself. Ordinary startup, the development refresh and `mj daemon restart`
/// all ask here while they hold the startup lock, so the answer they act on
/// is the one for the daemon that lock lets them replace.
fn daemon_build(metadata: &DaemonMetadata, placement: &DaemonPlacement) -> Result<DaemonBuild> {
    let daemon =
        BuildIdentity::parse(&metadata.build_version).context("parse daemon build version")?;
    let client = this_build();
    // A daemon in a container runs the image's `mj`, whose file times are the
    // image's: the same version and revision is the same build.
    let order = if placement.container().is_some() && daemon.same_source(client) {
        DaemonBuildOrder::Same
    } else {
        compare_daemon_build(&daemon, client)
    };
    Ok(DaemonBuild {
        release: daemon.version().cmp_precedence(client.version()),
        order,
    })
}

/// The sentence naming both builds, followed by what this client does.
fn daemon_build_notice(metadata: &DaemonMetadata, decision: &str) -> String {
    let daemon = BuildIdentity::parse(&metadata.build_version)
        .map_or_else(|_| metadata.build_version.clone(), |build| build.describe());
    format!(
        "The running daemon is build {daemon}; this client is build {}. {decision}",
        this_build().describe()
    )
}

/// Say once per process that this client keeps using a daemon it will not
/// replace. Every command, and every dashboard action, comes through startup,
/// and the reason does not change between them.
fn kept_daemon_notice(message: String) {
    static SAID: std::sync::atomic::AtomicBool = std::sync::atomic::AtomicBool::new(false);
    if !SAID.swap(true, std::sync::atomic::Ordering::Relaxed) {
        startup_notice(message);
    } else {
        tracing::info!("{message}");
    }
}

/// What the running daemon, if any, is to this client.
enum ExistingDaemon {
    /// None runs, so one has to be started.
    Absent,
    ExitedContainer(DaemonMetadata),
    PendingContainer(ContainerDaemonRecord),
    Replaced,
    /// A recorded daemon still owns the store or has a live process.
    Unanswered(DaemonMetadata),
    /// It answers and this client may use it.
    Use(DaemonClient),
    /// It answers but has to be replaced first. `notice` is what to tell the
    /// person when the replacement starts.
    Replace {
        metadata: DaemonMetadata,
        placement: DaemonPlacement,
        notice: Option<String>,
    },
}

/// The one decision about the running daemon. Wire compatibility alone does
/// not imply application readiness: an older release may lack migrations or
/// fixes without changing the protocol. A same-version development build can
/// also need a migration. Only the replacement daemon may perform that work.
///
/// Deciding needs the startup lock in either mode, so the daemon it looks at
/// is not being started or replaced meanwhile. Only an exclusive holder may
/// act on [`ExistingDaemon::Replace`], through [`prepare_existing_daemon`].
async fn inspect_existing_daemon(_held: &SharedStartGuard) -> Result<ExistingDaemon> {
    decide_existing_daemon().await
}

#[derive(Debug)]
enum DaemonRelease {
    StillOwned,
    Exited,
    Replaced,
    Unknown(String),
}

fn same_daemon_endpoint(current: &DaemonMetadata, previous: &DaemonMetadata) -> bool {
    current.address == previous.address && current.token == previous.token
}

fn matching_container_owner(metadata: &DaemonMetadata) -> Result<Option<ContainerDaemonRecord>> {
    Ok(read_container_owner()?.filter(|record| record.matches(metadata)))
}

fn missing_container_owner_reason(error: Option<anyhow::Error>) -> String {
    let detail = error.map_or_else(String::new, |error| format!(" ({error:#})"));
    format!(
        "daemon.json records a container daemon (pid: 0) without a matching daemon-container.json \
         owner record{detail}. Mjolnir cannot verify whether it exited. Verify that no container \
         daemon is running, then run `mj daemon stop --force` to clear the stale record."
    )
}

async fn probe_daemon_release(metadata: &DaemonMetadata) -> Result<DaemonRelease> {
    let previous = metadata.clone();
    let owner = mj_core::runtime::spawn_blocking(move || {
        if read_metadata_any().is_ok_and(|current| !same_daemon_endpoint(&current, &previous)) {
            return Err(DaemonRelease::Replaced);
        }
        if previous.pid == 0 {
            return match matching_container_owner(&previous) {
                Ok(Some(record)) => Ok(record),
                other => Err(DaemonRelease::Unknown(missing_container_owner_reason(
                    other.err(),
                ))),
            };
        }
        let status = match ControllerStoreGuard::try_acquire() {
            Ok(None) => Ok(true),
            // The daemon released the store and is exiting. Nothing is
            // signalled here, so a PID that still exists is waited for even
            // when its command line is already gone; the caller's timeout
            // bounds the wait.
            Ok(Some(_guard)) => Ok(host_pid(previous.pid) != HostPid::NotDaemon),
            Err(error) => Err(error),
        };
        Err(match status {
            Ok(true) => DaemonRelease::StillOwned,
            Ok(false) => DaemonRelease::Exited,
            Err(error) => DaemonRelease::Unknown(format!("{error:#}")),
        })
    })
    .await
    .context("inspect daemon ownership task failed")?;
    let record = match owner {
        Ok(record) => record,
        Err(release) => return Ok(release),
    };
    Ok(
        match container::probe_container_daemon(record.runtime, &record.container_id).await {
            container::ContainerDaemonStatus::Running => DaemonRelease::StillOwned,
            container::ContainerDaemonStatus::Exited { .. } => DaemonRelease::Exited,
            container::ContainerDaemonStatus::Unknown(reason) => DaemonRelease::Unknown(reason),
        },
    )
}

const UNREADABLE_CONTAINER_OWNER_RECOVERY: &str = "Verify that no container daemon is running, then run `mj daemon stop --force` to clear the unreadable daemon-container.json";

async fn unpublished_container() -> Result<ExistingDaemon> {
    Ok(mj_core::runtime::spawn_blocking(read_container_owner)
        .await
        .context("read container daemon ownership task failed")?
        .context(UNREADABLE_CONTAINER_OWNER_RECOVERY)?
        .map_or(ExistingDaemon::Absent, ExistingDaemon::PendingContainer))
}

async fn unanswered(metadata: DaemonMetadata) -> Result<ExistingDaemon> {
    match probe_daemon_release(&metadata).await? {
        DaemonRelease::Exited if metadata.pid == 0 => Ok(ExistingDaemon::ExitedContainer(metadata)),
        DaemonRelease::Exited => unpublished_container().await,
        DaemonRelease::Replaced => Ok(ExistingDaemon::Replaced),
        DaemonRelease::StillOwned => Ok(ExistingDaemon::Unanswered(metadata)),
        DaemonRelease::Unknown(reason) => Err(anyhow!(reason)),
    }
}

async fn decide_existing_daemon() -> Result<ExistingDaemon> {
    let metadata = mj_core::runtime::spawn_blocking(|| match read_metadata_any() {
        Ok(metadata) => Ok(Some(metadata)),
        Err(error) if daemon_not_running(&error).is_some() => Ok(None),
        Err(error) => match ControllerStoreGuard::try_acquire()
            .context("check controller ownership after failing to read daemon.json")?
        {
            Some(_unowned) => Ok(None),
            None => {
                Err(error).context("the controller store is owned but daemon.json is unreadable")
            }
        },
    })
    .await
    .context("read daemon metadata task failed")??;
    let Some(metadata) = metadata else {
        return unpublished_container().await;
    };
    if let Err(error) = ensure_supported_daemon_protocol(&metadata) {
        return match unanswered(metadata).await? {
            ExistingDaemon::Unanswered(_) => Err(error),
            verdict => Ok(verdict),
        };
    }
    if metadata.protocol_version < PROTOCOL_VERSION {
        let placement = if metadata.pid == 0 {
            // A reachable pre-tracking container can name its engine via
            // Identity. Its endpoint alone cannot establish ownership on exit.
            daemon_identity_or_legacy(&metadata).await.placement
        } else {
            legacy_placement(metadata.pid)
        };
        if !matches!(
            placement,
            DaemonPlacement::Container {
                runtime: Some(_),
                ..
            }
        ) {
            match unanswered(metadata.clone()).await? {
                ExistingDaemon::Unanswered(_) => {}
                verdict => return Ok(verdict),
            }
        }
        let build = daemon_build(&metadata, &placement)?;
        ensure!(
            !build.daemon_is_newer(),
            "refusing to replace a newer daemon with this client: {}",
            daemon_build_notice(&metadata, "Run the daemon's build instead.")
        );
        return Ok(ExistingDaemon::Replace {
            metadata,
            placement,
            notice: None,
        });
    }
    let Ok(mut client) = DaemonClient::connect(metadata.clone()).await else {
        return unanswered(metadata).await;
    };
    // Discovery has no outer readiness clock. A silent endpoint must let
    // prepare_existing_daemon check ownership and update its wait notice.
    if !matches!(
        tokio::time::timeout(Duration::from_secs(2), ping_daemon(&mut client)).await,
        Ok(Ok(()))
    ) {
        return unanswered(metadata).await;
    }
    // This protocol reports its own placement. A failed discovery cannot safely
    // decide whether to use or replace it, and may have interrupted the connection.
    let identity = request_daemon_identity(&mut client)
        .await
        .context("read the running daemon's identity")?;
    let placement = daemon_placement(&metadata, Some(identity.placement));
    let build = daemon_build(&metadata, &placement)?;
    // A container daemon's store is in its volume; the host store says
    // nothing about it. The daemon reports its own migration failure.
    if placement.container().is_none()
        && let Err(error) = check_store_readiness().await
    {
        let needs_migration = error.chain().any(|cause| {
            cause
                .downcast_ref::<mj_core::storage::StoreSchemaMismatch>()
                .is_some_and(|mismatch| {
                    mismatch.reason == mj_core::storage::StoreSchemaMismatchReason::NeedsMigration
                })
        });
        if !needs_migration {
            return Err(error);
        }
        ensure!(
            !build.daemon_is_newer(),
            "a newer daemon has not completed database initialization: {error:#}"
        );
        return Ok(ExistingDaemon::Replace {
            metadata,
            placement,
            notice: None,
        });
    }
    match build.order {
        DaemonBuildOrder::Same => {
            // Settings choose where the daemon runs; the next client of the
            // same build moves it there through the ordinary handoff, which
            // leaves workers running.
            let running = placement.container().map(str::to_owned);
            // A configuration this client cannot read leaves the daemon be.
            let configured = match load_daemon_config().await {
                Ok(daemon) => match resolve_placement(&daemon).await {
                    Ok(placement) => Some(placement.container().map(str::to_owned)),
                    Err(error) => {
                        tracing::warn!(
                            error = format!("{error:#}"),
                            "could not resolve where Settings run the daemon"
                        );
                        None
                    }
                },
                Err(_) => None,
            };
            if let Some(configured) = configured
                && configured != running
            {
                let notice = match &configured {
                    Some(container) => format!(
                        "Settings run the Mjolnir daemon in container {container}; moving it there."
                    ),
                    None => "Settings run the Mjolnir daemon on this computer; moving it out of \
                             its container."
                        .to_owned(),
                };
                return Ok(ExistingDaemon::Replace {
                    metadata,
                    placement,
                    notice: Some(notice),
                });
            }
        }
        DaemonBuildOrder::Older => {
            let notice = daemon_build_notice(
                &metadata,
                "This client's build is newer; replacing the daemon.",
            );
            return Ok(ExistingDaemon::Replace {
                metadata,
                placement,
                notice: Some(notice),
            });
        }
        // Same release, protocol and readable store: the older client can use
        // the newer daemon, and must not replace it.
        DaemonBuildOrder::Newer => kept_daemon_notice(daemon_build_notice(
            &metadata,
            "The daemon's build is newer, so it keeps running and this client uses it.",
        )),
        DaemonBuildOrder::Unknown => kept_daemon_notice(daemon_build_notice(
            &metadata,
            "Mjolnir cannot tell which build is newer, so the daemon keeps running and this \
             client uses it. Run `mj daemon restart` to replace it with this build.",
        )),
    }
    Ok(ExistingDaemon::Use(client))
}

enum PreparedDaemon {
    Ready(DaemonClient),
    Launch {
        prior_unpublished: Option<ContainerDaemonRecord>,
    },
}

/// Act on [`decide_existing_daemon`] while holding the startup lock
/// exclusively: use the running daemon, or replace it and report that none is
/// running yet. A recorded daemon that does not answer is waited for until it
/// answers or provably exits; starting another beside it could leave two
/// daemons serving one instance.
async fn prepare_existing_daemon(
    startup: &StartLockHeld<'_>,
    prepared: &mut PreparedDaemonLaunch,
    cancelled: &mut Option<&AtomicBool>,
) -> Result<PreparedDaemon> {
    let asked = Instant::now();
    let mut notice_at = asked + START_NOTICE_DELAY;
    loop {
        match run_cancellable(*cancelled, decide_existing_daemon()).await? {
            ExistingDaemon::Absent => {
                return Ok(PreparedDaemon::Launch {
                    prior_unpublished: None,
                });
            }
            ExistingDaemon::Use(client) => return Ok(PreparedDaemon::Ready(client)),
            ExistingDaemon::ExitedContainer(metadata) => clear_exited_daemon(&metadata)?,
            ExistingDaemon::PendingContainer(record) => {
                if matches!(
                    run_cancellable(*cancelled, adopt_container_daemon(&record)).await?,
                    ContainerAdoption::Exited
                ) {
                    return Ok(PreparedDaemon::Launch {
                        prior_unpublished: Some(record),
                    });
                }
            }
            ExistingDaemon::Replaced => {}
            ExistingDaemon::Replace {
                metadata,
                placement,
                notice,
            } => {
                match notice {
                    Some(notice) => startup_notice(notice),
                    None => tracing::info!(
                        daemon_protocol = metadata.protocol_version,
                        client_protocol = PROTOCOL_VERSION,
                        daemon_build = %metadata.build_version,
                        "the daemon is an older protocol or release, or its store needs a migration; replacing it"
                    ),
                }
                run_cancellable(*cancelled, async { Ok(()) }).await?;
                *cancelled = None;
                replace_daemon(startup, &metadata, &placement, prepared).await?;
            }
            ExistingDaemon::Unanswered(metadata) => {
                if Instant::now() >= notice_at {
                    let waited = asked.elapsed().as_secs();
                    tracing::info!(
                        pid = metadata.pid,
                        address = %metadata.address,
                        waited_s = waited,
                        "the recorded daemon has not answered and has not exited"
                    );
                    startup_notice(format!(
                        "The Mjolnir daemon at {} has not answered for {waited}s and is still \
                         running; waiting for it to answer or exit.",
                        metadata.address
                    ));
                    notice_at = Instant::now() + startup_notice_interval();
                }
                run_cancellable(*cancelled, async {
                    tokio::time::sleep(RETRY_DELAY).await;
                    Ok(())
                })
                .await?;
            }
        }
    }
}

fn pending_container_metadata(record: &ContainerDaemonRecord) -> DaemonMetadata {
    DaemonMetadata {
        protocol_version: record.protocol_version.unwrap_or(PROTOCOL_VERSION),
        pid: 0,
        address: record.address,
        token: record.token.clone(),
        started_at: record.started_at.clone(),
        build_version: String::new(),
        instance_id: String::new(),
        placement: DaemonPlacement::Container {
            name: record.container_name.clone(),
            runtime: Some(record.runtime),
        },
    }
}

async fn connect_ready_container(metadata: &DaemonMetadata) -> Result<DaemonClient> {
    let mut client = DaemonClient::connect(metadata.clone()).await?;
    ping_daemon(&mut client).await?;
    Ok(client)
}

async fn request_daemon_identity(client: &mut DaemonClient) -> Result<DaemonIdentity> {
    match client.request_single(DaemonAction::Identity).await? {
        DaemonReply::Identity(identity) => Ok(identity),
        reply => bail!("unexpected daemon identity reply {reply:?}"),
    }
}

async fn container_daemon_may_be_alive(runtime: DaemonRuntime, id: &str) -> bool {
    !matches!(
        container::probe_container_daemon(runtime, id).await,
        container::ContainerDaemonStatus::Exited { .. }
    )
}

enum ContainerAdoption {
    Published,
    Exited,
}

async fn adopt_container_daemon(record: &ContainerDaemonRecord) -> Result<ContainerAdoption> {
    match container::probe_container_daemon(record.runtime, &record.container_id).await {
        container::ContainerDaemonStatus::Exited { .. } => {
            return Ok(ContainerAdoption::Exited);
        }
        container::ContainerDaemonStatus::Unknown(reason) => bail!("{reason}"),
        container::ContainerDaemonStatus::Running => {}
    }

    let metadata = pending_container_metadata(record);
    let outcome = wait_for_ready_daemon(
        || container_daemon_may_be_alive(record.runtime, &record.container_id),
        || async {
            let mut client = connect_ready_container(&metadata).await?;
            request_daemon_identity(&mut client).await
        },
        |waited| {
            startup_notice(format!(
                "Mjolnir daemon container {} has been starting for {}s; still waiting.",
                record.container_name,
                waited.as_secs()
            ))
        },
    )
    .await;
    match outcome {
        StartupOutcome::Ready(identity) => {
            if let (Some(address), Some(token)) = (record.api_address, &record.api_token) {
                write_api_endpoint(&ApiEndpointMetadata {
                    address,
                    token: token.clone(),
                    pid: 0,
                    instance_id: identity.instance_id.clone(),
                    protocol_version: metadata.protocol_version,
                })?;
            }
            write_launcher_metadata(&DaemonMetadata {
                placement: daemon_placement(&metadata, Some(identity.placement)),
                build_version: identity.build_version,
                instance_id: identity.instance_id,
                ..metadata
            })?;
            Ok(ContainerAdoption::Published)
        }
        StartupOutcome::Exited => Ok(ContainerAdoption::Exited),
        StartupOutcome::StillStarting {
            last_error,
            probe_pending,
        } => {
            bail!(startup_wait_failure(
                &format!("container {}", record.container_name),
                last_error,
                probe_pending
            ))
        }
    }
}

/// Refuse to stop a daemon when the one that would replace it cannot read the
/// configuration and would exit at startup, leaving the instance stopped.
/// `action` finishes "The Mjolnir daemon was not ...".
fn ensure_config_loads(config_path: &Path, action: &str) -> Result<()> {
    mj_core::config::Config::load_from(config_path).map(|_| ()).map_err(|error| {
        anyhow!(
            "{error:#}. The Mjolnir daemon was not {action}; fix the configuration and try again."
        )
    })
}

/// The daemon a restart produced.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct RestartedDaemon {
    pub pid: u32,
    /// Whether the daemon runs this client's build, as the daemon reports it.
    pub runs_this_build: Option<bool>,
}

/// How many times a restart stops the daemon it finds and starts its own.
///
/// The startup lock excludes a client that has not started its daemon yet, but
/// not one that started it just before this restart took the lock, so one
/// retry is worth making. A second loss means that client is producing daemons
/// faster than they can be replaced, which is a report rather than a race to
/// keep running.
const RESTART_ATTEMPTS: usize = 2;

/// Stop this instance, including when the daemon is already absent. The
/// startup lock is held throughout, so a stop cannot call the daemon absent
/// while another client is still launching it. Returns whether a running
/// daemon was stopped.
pub(crate) async fn stop_instance(force: bool) -> Result<bool> {
    mj_core::config::ensure_may_control_store(
        DataLayout::current().root(),
        "stop the Mjolnir daemon",
    )?;
    let startup = acquire_start_guard(DataLayout::current().daemon_start_lock()).await?;
    stop_instance_holding(&startup, force).await
}

/// [`stop_instance`] for a caller that already holds the startup lock and
/// needs it held after the stop, as `mj daemon fence` does.
pub(crate) async fn stop_instance_holding(startup: &DaemonStartGuard, force: bool) -> Result<bool> {
    let startup = &StartLockHeld::from(startup);
    let fallback = if force {
        StopFallback::Force
    } else {
        StopFallback::Graceful
    };
    cleanup_launch_files()?;
    let mut absent_deadline: Option<Instant> = None;
    let mut stopped_any = false;
    let stopped = loop {
        match read_metadata_any() {
            Ok(metadata) => {
                absent_deadline = None;
                match mj_core::daemon_launch::stop_after_probe(
                    mj_core::daemon_launch::StopProbeObservation::MetadataAvailable,
                ) {
                    mj_core::daemon_launch::StopProbeDecision::ContactDaemon => {}
                    _ => unreachable!(),
                }
                stopped_any |= stop_daemon(startup, &metadata, fallback, None).await?;
                if read_metadata_any()
                    .is_ok_and(|current| !same_daemon_endpoint(&current, &metadata))
                {
                    continue;
                }
                if metadata.pid == 0 {
                    break stopped_any;
                }
                clear_exited_daemon(&metadata)?;
            }
            Err(error) if daemon_not_running(&error).is_some() => {
                let deadline =
                    *absent_deadline.get_or_insert_with(|| Instant::now() + STOP_TIMEOUT);
                match read_container_owner() {
                    Ok(Some(record)) => {
                        break stop_pending_container(startup, &record, force).await?
                            || stopped_any;
                    }
                    Err(_) if force => {
                        clear_unreadable_container_owner()?;
                        break true;
                    }
                    Err(error) => return Err(error.context(UNREADABLE_CONTAINER_OWNER_RECOVERY)),
                    Ok(None) => {}
                }
                let probe = probe_fenced_store().await?;
                let observation = match &probe {
                    FencedStoreProbe::Free {
                        owner_launch_id: Some(_),
                    } => mj_core::daemon_launch::StopProbeObservation::StoreFreeWithOwner,
                    FencedStoreProbe::Free {
                        owner_launch_id: None,
                    } => mj_core::daemon_launch::StopProbeObservation::StoreFree,
                    FencedStoreProbe::Busy if Instant::now() >= deadline => {
                        mj_core::daemon_launch::StopProbeObservation::StoreBusyTimedOut
                    }
                    FencedStoreProbe::Busy => {
                        mj_core::daemon_launch::StopProbeObservation::StoreBusy
                    }
                };
                match mj_core::daemon_launch::stop_after_probe(observation) {
                    mj_core::daemon_launch::StopProbeDecision::ReportAbsent => break stopped_any,
                    mj_core::daemon_launch::StopProbeDecision::WaitForWaiter => {
                        let FencedStoreProbe::Free {
                            owner_launch_id: Some(id),
                        } = probe
                        else {
                            unreachable!()
                        };
                        wait_for_exit_waiter(&id, None).await?;
                        match cleanup_store_owner(id).await? {
                            StoreOwnerCleanup::Cleared | StoreOwnerCleanup::StoreChanged => {
                                absent_deadline = None;
                                continue;
                            }
                            // Store was verified free and unchanged under the fence; avoid spinning if unlink fails.
                            StoreOwnerCleanup::RemoveFailed => break stopped_any,
                        }
                    }

                    mj_core::daemon_launch::StopProbeDecision::Wait => {
                        tokio::time::sleep(RETRY_DELAY).await
                    }
                    mj_core::daemon_launch::StopProbeDecision::ReportStillRunning => {
                        bail!("daemon store is still owned after the stop deadline")
                    }
                    mj_core::daemon_launch::StopProbeDecision::ContactDaemon => unreachable!(),
                }
            }
            Err(error) => return Err(error),
        }
    };
    retire_legacy_node();
    Ok(stopped)
}

fn cleanup_launch_files() -> Result<()> {
    let layout = DataLayout::current();
    let directory = layout.daemon_launches_dir();
    mj_core::config::create_owner_only_directory(&directory)?;
    // Admission files are never locked by cleanup: doing so could make a
    // stale daemon mistake cleanup for its live launch client. Waiter
    // files are removed only while locked, so live waiters remain visible.
    for entry in fs::read_dir(&directory)? {
        let entry = entry?;
        if !entry.file_type()?.is_file() {
            continue;
        }
        let path = entry.path();
        let name = entry.file_name();
        let Some(name) = name.to_str() else {
            continue;
        };
        if !name.starts_with("launch-") || !name.ends_with(".lock") {
            continue;
        }
        if name.ends_with(".waiter.lock") {
            let file = match OpenOptions::new().read(true).write(true).open(&path) {
                Ok(file) => file,
                Err(error) if error.kind() == std::io::ErrorKind::NotFound => continue,
                Err(error) => return Err(error).context("open old daemon waiter lock"),
            };
            let lock = match file.try_lock() {
                Ok(()) => mj_core::file_lock::FileLock::new(file),
                Err(std::fs::TryLockError::WouldBlock) => continue,
                Err(std::fs::TryLockError::Error(error)) => {
                    return Err(error).context("lock old daemon waiter");
                }
            };
            match fs::remove_file(&path) {
                Ok(()) => {}
                Err(error) if error.kind() == std::io::ErrorKind::NotFound => {}
                Err(error) => {
                    tracing::warn!(%error, path = %path.display(), "could not remove old daemon waiter lock")
                }
            }
            lock.release()?;
        } else if let Err(error) = fs::remove_file(&path)
            && error.kind() != std::io::ErrorKind::NotFound
        {
            return Err(error)
                .with_context(|| format!("remove stale daemon admission {}", path.display()));
        }
    }
    Ok(())
}

#[derive(Debug, PartialEq, Eq)]
enum FencedStoreProbe {
    Busy,
    Free { owner_launch_id: Option<String> },
}

fn read_store_owner(layout: &DataLayout) -> Result<Option<String>> {
    let path = layout.daemon_store_owner();
    match fs::read(&path) {
        Ok(bytes) => match std::str::from_utf8(&bytes) {
            Ok(value) if mj_core::daemon_exit::valid_launch_id(value.trim()) => {
                Ok(Some(value.trim().to_owned()))
            }
            _ => {
                tracing::warn!(path = %path.display(), "invalid daemon store owner identity");
                Ok(None)
            }
        },
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => Ok(None),
        Err(error) => Err(error)
            .with_context(|| format!("could not read daemon store owner {}", path.display())),
    }
}

async fn probe_fenced_store() -> Result<FencedStoreProbe> {
    mj_core::runtime::spawn_blocking(|| {
        let layout = DataLayout::current();
        mj_core::config::create_owner_only_directory(layout.root())?;
        let Some(_fence) =
            mj_core::file_lock::FileLock::try_acquire(&layout.daemon_store_fence_lock())?
        else {
            return Ok(FencedStoreProbe::Busy);
        };
        if !ControllerStoreGuard::lock_is_free()? {
            return Ok(FencedStoreProbe::Busy);
        }
        Ok(FencedStoreProbe::Free {
            owner_launch_id: read_store_owner(&layout)?,
        })
    })
    .await
    .context("probe fenced store task failed")?
}

async fn fenced_store_is_free() -> Result<bool> {
    mj_core::runtime::spawn_blocking(|| {
        let layout = DataLayout::current();
        mj_core::config::create_owner_only_directory(layout.root())?;
        let Some(_fence) =
            mj_core::file_lock::FileLock::try_acquire(&layout.daemon_store_fence_lock())?
        else {
            return Ok(false);
        };
        ControllerStoreGuard::lock_is_free()
    })
    .await
    .context("probe fenced store task failed")?
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum StoreOwnerCleanup {
    Cleared,
    StoreChanged,
    RemoveFailed,
}

async fn cleanup_store_owner(id: String) -> Result<StoreOwnerCleanup> {
    mj_core::runtime::spawn_blocking(move || {
        let layout = DataLayout::current();
        let Some(_fence) =
            mj_core::file_lock::FileLock::try_acquire(&layout.daemon_store_fence_lock())?
        else {
            return Ok(StoreOwnerCleanup::StoreChanged);
        };
        if !ControllerStoreGuard::lock_is_free()?
            || read_store_owner(&layout)?.as_deref() != Some(id.as_str())
        {
            return Ok(StoreOwnerCleanup::StoreChanged);
        }
        let mut outcome = StoreOwnerCleanup::Cleared;
        if let Err(error) = fs::remove_file(layout.daemon_store_owner())
            && error.kind() != std::io::ErrorKind::NotFound
        {
            tracing::warn!(%error, "could not remove daemon store owner");
            outcome = StoreOwnerCleanup::RemoveFailed;
        }
        let path = layout.daemon_launch_waiter_lock(&id);
        if let Ok(file) = OpenOptions::new().read(true).write(true).open(&path)
            && file.try_lock().is_ok()
        {
            let lock = mj_core::file_lock::FileLock::new(file);
            if let Err(error) = fs::remove_file(&path)
                && error.kind() != std::io::ErrorKind::NotFound
            {
                tracing::warn!(%error, path = %path.display(), "could not remove old daemon waiter lock");
            }
            lock.release()?;
        }
        Ok(outcome)
    })
    .await
    .context("cleanup daemon store owner task failed")?
}

// Only this launch holds its unique admission lock. The startup lock remains
// held for this guard's lifetime, through readiness or failure.
struct LaunchAdmission {
    id: String,
    path: PathBuf,
    lock: Option<mj_core::file_lock::FileLock>,
}

impl LaunchAdmission {
    fn create() -> Result<Self> {
        let layout = DataLayout::current();
        let directory = layout.daemon_launches_dir();
        mj_core::config::create_owner_only_directory(&directory)?;
        cleanup_launch_files()?;
        let id = random_token()?;
        let path = layout.daemon_launch_lock(&id);
        let mut options = OpenOptions::new();
        options.create_new(true).read(true).write(true);
        #[cfg(unix)]
        {
            use std::os::unix::fs::OpenOptionsExt;
            options.mode(0o600);
        }
        let file = options.open(&path).context("create daemon launch lock")?;
        file.try_lock()
            .map_err(|error| anyhow!("lock daemon launch admission: {error}"))?;
        let lock = mj_core::file_lock::FileLock::new(file);
        options
            .open(layout.daemon_launch_waiter_lock(&id))
            .context("create daemon launch waiter lock")?;
        Ok(Self {
            id,
            path,
            lock: Some(lock),
        })
    }

    fn clear(mut self) -> Result<()> {
        self.lock.take().expect("launch lock is held").release()?;
        match fs::remove_file(&self.path) {
            Ok(()) => Ok(()),
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => Ok(()),
            Err(error) => Err(error).context("remove daemon launch lock"),
        }
    }
}

impl Drop for LaunchAdmission {
    fn drop(&mut self) {
        if let Some(lock) = self.lock.take() {
            drop(lock);
            if let Err(error) = fs::remove_file(&self.path)
                && error.kind() != std::io::ErrorKind::NotFound
            {
                tracing::warn!(%error, path = %self.path.display(), "could not remove daemon launch lock");
            }
        }
    }
}

/// Older waiters never locked this file, so they retain the previous stop behavior.
async fn wait_for_exit_waiter(id: &str, caller_cancelled: Option<Arc<AtomicBool>>) -> Result<()> {
    let path = DataLayout::current().daemon_launch_waiter_lock(id);
    use mj_core::daemon_launch::{StopDecision, StopObservation, stop_after_signal};
    let file = match OpenOptions::new().read(true).write(true).open(&path) {
        Ok(file) => Some(file),
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => None,
        Err(error) => return Err(error).context("open daemon exit waiter lock"),
    };
    let observation = match &file {
        None => StopObservation::ExitedWaiterGone,
        Some(file) => match file.try_lock() {
            Ok(()) => {
                file.unlock().context("unlock daemon exit waiter")?;
                StopObservation::ExitedWaiterGone
            }
            Err(std::fs::TryLockError::WouldBlock) => StopObservation::ExitedWaiterAlive,
            Err(std::fs::TryLockError::Error(error)) => {
                return Err(error).context("lock daemon exit waiter");
            }
        },
    };
    match stop_after_signal(observation) {
        StopDecision::ReportStopped => return Ok(()),
        StopDecision::WaitForWaiter => {}
        _ => unreachable!("waiter observation"),
    }
    let file = file.expect("live waiter file");
    let pid = fs::read_to_string(&path).unwrap_or_default();
    let pid = pid.trim();
    if pid.is_empty() {
        eprintln!("waiting for the daemon exit waiter to finish");
    } else {
        eprintln!("waiting for the daemon exit waiter (pid {pid}) to finish");
    }
    mj_core::runtime::spawn_blocking(move || {
        mj_core::file_lock::FileLock::acquire_cancellable(file, &|| {
            caller_cancelled
                .as_ref()
                .is_some_and(|cancelled| cancelled.load(Ordering::Relaxed))
        })
    })
    .await
    .context("daemon exit waiter lock task failed")??
    .release()?;
    Ok(())
}

fn clear_unreadable_container_owner() -> Result<()> {
    let path = container_owner_path();
    fs::remove_file(&path).with_context(|| format!("remove {}", path.display()))?;
    eprintln!(
        "Cleared the unreadable container daemon record in {}.",
        path.display()
    );
    Ok(())
}

async fn stop_pending_container(
    startup: &StartLockHeld<'_>,
    record: &ContainerDaemonRecord,
    force: bool,
) -> Result<bool> {
    match container::probe_container_daemon(record.runtime, &record.container_id).await {
        container::ContainerDaemonStatus::Exited {
            container_running: false,
        } => {
            // A stopped or absent container cannot start a delayed exec.
            clear_container_owner(record)?;
            Ok(false)
        }
        container::ContainerDaemonStatus::Running
        | container::ContainerDaemonStatus::Exited {
            container_running: true,
        } if force => {
            container::stop(record.runtime, &record.container_id).await?;
            clear_container_owner(record)?;
            Ok(true)
        }
        container::ContainerDaemonStatus::Exited {
            container_running: true,
        } => {
            // Keep credentials while the container runs so a delayed exec remains
            // discoverable and any same-target retry reuses the same token.
            Ok(false)
        }
        container::ContainerDaemonStatus::Unknown(reason) => Err(anyhow!(reason)),
        container::ContainerDaemonStatus::Running => {
            stop_daemon(
                startup,
                &pending_container_metadata(record),
                StopFallback::Graceful,
                None,
            )
            .await
        }
    }
}

/// Stop the running Mjolnir daemon and start one from this client's executable.
///
/// The startup lock is held from before the stop until the replacement has
/// answered a request. Every client that starts a daemon takes that lock
/// first, including clients built before this function existed, so none of
/// them can install a daemon of its own in the gap the stop opens. Without
/// that, an attached client running an older build wins the gap and the
/// restart reports someone else's daemon as the one it was asked for.
pub async fn restart_daemon() -> Result<RestartedDaemon> {
    restart_daemon_cancellable(Arc::new(AtomicBool::new(false))).await
}

pub(crate) async fn restart_daemon_cancellable(
    cancelled: Arc<AtomicBool>,
) -> Result<RestartedDaemon> {
    restart_daemon_cancellable_with(cancelled, host_daemon_login_environment).await
}

async fn restart_daemon_cancellable_with<F>(
    cancelled: Arc<AtomicBool>,
    discover: F,
) -> Result<RestartedDaemon>
where
    F: Fn() -> Result<Option<mj_harness_install::login_environment::Environment>>
        + Clone
        + Send
        + 'static,
{
    mj_core::config::ensure_may_control_store(
        DataLayout::current().root(),
        "restart the Mjolnir daemon",
    )?;
    // A daemon that cannot read its configuration exits at once. Find that out
    // while the old one still runs.
    ensure_config_loads(&mj_core::config::config_path(), "restarted")?;
    let startup = run_cancellable(
        Some(&cancelled),
        acquire_start_guard(DataLayout::current().daemon_start_lock()),
    )
    .await?;
    let held = StartLockHeld::from(&startup);
    let mut prepared = PreparedDaemonLaunch::default();
    for attempt in 1..=RESTART_ATTEMPTS {
        let mut stopped_existing = false;
        run_cancellable(Some(&cancelled), prepared.resolve(discover.clone())).await?;
        if let Err(error) = read_metadata_any()
            && daemon_not_running(&error).is_some()
            && let Some(record) = read_container_owner()?
        {
            run_cancellable(Some(&cancelled), adopt_container_daemon(&record)).await?;
        }
        if let Ok(metadata) = read_metadata_any() {
            // An explicit restart may replace a build it cannot order, but
            // never a newer one: that is a downgrade, which `mj daemon stop`
            // makes deliberate.
            let identity = run_cancellable(Some(&cancelled), async {
                Ok(daemon_identity_or_legacy(&metadata).await)
            })
            .await?;
            ensure!(
                !daemon_build(&metadata, &identity.placement)?.daemon_is_newer(),
                "{}",
                daemon_build_notice(
                    &metadata,
                    "The daemon's build is newer, so it was not restarted. Run `mj daemon \
                     restart` from the daemon's build, or run `mj daemon stop` first to \
                     start this older build instead."
                )
            );
            run_cancellable(
                Some(&cancelled),
                ensure_container_owner_recorded(&held, &metadata, &identity.placement),
            )
            .await?;
            run_cancellable(Some(&cancelled), async { Ok(()) }).await?;
            // Keep restart's ability to stop an unresponsive tracked daemon.
            // Clearing an untracked container record requires explicit stop --force.
            stop_daemon(
                &held,
                &metadata,
                StopFallback::Restart,
                Some(cancelled.clone()),
            )
            .await?;
            stopped_existing = true;
        }
        let mut client = connect_or_start_prepared(
            &held,
            &mut prepared,
            (!stopped_existing).then_some(cancelled.as_ref()),
        )
        .await?;
        let status = client.status().await?;
        let identity = client.identity().await?;
        let runs_this_build = daemon_runs_this_build(&identity)?;
        if runs_this_build != Some(false) || attempt == RESTART_ATTEMPTS {
            return restart_verdict(status.pid, &identity, runs_this_build);
        }
    }
    unreachable!("the final attempt always returns a verdict")
}

/// Turn one build-identity answer into the restart's result.
///
/// This is separate from the restart itself so the outcome can be exercised
/// without starting daemons. It is also the decision the command used to skip:
/// reporting success on a changed process id alone is what let a restart
/// announce a daemon running code the caller had just replaced.
fn restart_verdict(
    pid: u32,
    identity: &DaemonIdentity,
    runs_this_build: Option<bool>,
) -> Result<RestartedDaemon> {
    if runs_this_build == Some(false) {
        let daemon = BuildIdentity::parse(&identity.build_version)
            .map_or_else(|_| identity.build_version.clone(), |build| build.describe());
        bail!(
            "Mjolnir daemon {pid} runs build {daemon}, not this build ({}). \
             Another attached client started it. Close clients from the \
             previous build, then run `mj daemon restart` again.",
            this_build().describe()
        );
    }
    Ok(RestartedDaemon {
        pid,
        runs_this_build,
    })
}

/// Why waiting for a launched daemon stopped.
enum StartupOutcome<T> {
    /// It answered a request.
    Ready(T),
    /// The launched process is gone.
    Exited,
    /// It is still alive but has not answered within [`START_TIMEOUT`].
    StillStarting {
        last_error: Option<anyhow::Error>,
        probe_pending: bool,
    },
}

/// Wait for a launched daemon to answer a request.
///
/// A daemon that is still alive is still starting: initialization runs before
/// it publishes its endpoint, so a slow start is not a failure and the wait
/// continues. Only the process leaving, or the hard [`START_TIMEOUT`] bound,
/// ends the wait without a client. The clock is Tokio's, so tests can drive it.
async fn wait_for_ready_daemon<T, Alive, Probe, Waiting, Notice>(
    is_alive: impl Fn() -> Alive,
    mut probe: Probe,
    notice: Notice,
) -> StartupOutcome<T>
where
    Alive: Future<Output = bool>,
    Probe: FnMut() -> Waiting,
    Waiting: Future<Output = Result<T>>,
    Notice: FnOnce(Duration),
{
    let started = tokio::time::Instant::now();
    let mut last_error = None;
    let mut probe_pending = false;
    tokio::select! {
        biased;
        ready = async {
            loop {
                probe_pending = true;
                match probe().await {
                    Ok(ready) => break ready,
                    Err(error) => last_error = Some(error),
                }
                probe_pending = false;
                tokio::time::sleep(RETRY_DELAY).await;
            }
        } => match mj_core::daemon_launch::launch_readiness(mj_core::daemon_launch::Readiness::Ready) {
            mj_core::daemon_launch::ReadinessDecision::Ready => return StartupOutcome::Ready(ready),
            _ => unreachable!(),
        },
        _ = async {
            loop {
                if !is_alive().await {
                    break;
                }
                match mj_core::daemon_launch::launch_readiness(mj_core::daemon_launch::Readiness::Pending) {
                    mj_core::daemon_launch::ReadinessDecision::Wait => {},
                    _ => unreachable!("pending readiness"),
                }
                tokio::time::sleep(Duration::from_secs(1)).await;
            }
        } => match mj_core::daemon_launch::launch_readiness(mj_core::daemon_launch::Readiness::WaiterExited) {
            mj_core::daemon_launch::ReadinessDecision::Failed => return StartupOutcome::Exited,
            _ => unreachable!(),
        },
        _ = async {
            tokio::time::sleep_until(started + START_NOTICE_DELAY).await;
            notice(started.elapsed());
            std::future::pending::<()>().await;
        } => unreachable!("the startup notice does not end the wait"),
        _ = tokio::time::sleep_until(started + START_TIMEOUT) => {}
    }
    match mj_core::daemon_launch::launch_readiness(
        mj_core::daemon_launch::Readiness::DeadlineExpired,
    ) {
        mj_core::daemon_launch::ReadinessDecision::Failed => StartupOutcome::StillStarting {
            last_error,
            probe_pending,
        },
        _ => unreachable!(),
    }
}

/// The daemon this client launched and where its log stood at launch.
#[derive(Debug, Clone)]
struct LaunchedDaemon {
    pid: u32,
    log_offset: u64,
    container: Option<container::ContainerLaunch>,
    service_unit: Option<(String, PathBuf, ServiceEnvironment)>,
    service_pid_unknown: bool,
    launch_id: Option<String>,
    started_at: Option<chrono::DateTime<chrono::Utc>>,
    prior_daemon_logs: HashSet<OsString>,
}

impl LaunchedDaemon {
    fn label(&self) -> String {
        match &self.container {
            Some(container) => format!("container {}", container.container_name),
            None if self.service_pid_unknown => match &self.service_unit {
                Some((unit, _, _)) => format!("(waiter unit {unit}, PID unknown)"),
                None => "(waiter PID unknown)".to_owned(),
            },
            None => format!("(waiter PID {})", self.pid),
        }
    }

    async fn is_alive(&self) -> bool {
        match &self.container {
            Some(container) => {
                container_daemon_may_be_alive(container.runtime, &container.container_id).await
            }
            None => {
                if self.service_pid_unknown {
                    #[cfg(target_os = "linux")]
                    if let Some((unit, _, environment)) = &self.service_unit {
                        let unit = unit.clone();
                        let environment = environment.clone();
                        return match mj_core::runtime::spawn_blocking(move || {
                            query_service_state(&environment, &unit)
                        })
                        .await
                        {
                            Ok(Ok(Some(false))) => false,
                            Ok(Ok(_)) => true,
                            Ok(Err(error)) => {
                                tracing::warn!(%error, "could not recheck daemon waiter service");
                                true
                            }
                            Err(error) => {
                                tracing::warn!(%error, "daemon waiter service recheck failed");
                                true
                            }
                        };
                    }
                    return true;
                }
                process_is_alive(self.pid)
            }
        }
    }

    async fn stop_failed_service(&self) {
        #[cfg(not(target_os = "linux"))]
        let _ = &self.service_unit;
        #[cfg(target_os = "linux")]
        if let Some((unit, _, environment)) = &self.service_unit {
            let unit = unit.clone();
            let environment = environment.clone();
            let result = mj_core::runtime::spawn_blocking(move || -> Result<()> {
                let mut show = std::process::Command::new("systemctl");
                show.env_clear().envs(&environment).args([
                    "--user",
                    "show",
                    "--value",
                    "--property=LoadState",
                    &unit,
                ]);
                let state = run_bounded(&mut show, SYSTEMD_QUERY_TIMEOUT)?;
                let status = state.status.context("query service load state timed out")?;
                ensure!(
                    status.success(),
                    "query service load state: {}",
                    String::from_utf8_lossy(&state.stderr)
                );
                match String::from_utf8_lossy(&state.stdout).trim() {
                    "not-found" => return Ok(()),
                    "loaded" => {}
                    other => bail!("unknown service load state {other:?}"),
                }
                let mut stop = std::process::Command::new("systemctl");
                stop.env_clear()
                    .envs(&environment)
                    .args(["--user", "stop", &unit]);
                let output = run_bounded(&mut stop, SYSTEMD_QUERY_TIMEOUT)?;
                let status = output.status.context("stop service timed out")?;
                ensure!(
                    status.success(),
                    "stop service: {}",
                    String::from_utf8_lossy(&output.stderr)
                );
                Ok(())
            })
            .await;
            match result {
                Ok(Ok(())) => {}
                Ok(Err(error)) => {
                    tracing::warn!(%error, "could not stop failed daemon waiter service")
                }
                Err(error) => {
                    tracing::warn!(%error, "failed daemon waiter service stop task failed")
                }
            }
        }
    }

    /// Include process diagnostics and detached stderr. Failures before logger
    /// initialization have only stderr; later failures also have a process log.
    async fn output_since_launch(&self, log_path: &Path) -> (PathBuf, String) {
        if let Some(container) = &self.container {
            let log = container::log_tail(
                container
                    .runtime
                    .engine()
                    .expect("a daemon container has an engine"),
                &container.container_id,
            )
            .await;
            return (
                PathBuf::from(format!("container {}", container.container_name)),
                log,
            );
        }
        let log_path = log_path.to_path_buf();
        let fallback_path = log_path.clone();
        let offset = self.log_offset;
        let pid = self.pid;
        let launch_id = self.launch_id.clone();
        let started_at = self.started_at;
        let prior_daemon_logs = self.prior_daemon_logs.clone();
        let output = mj_core::runtime::spawn_blocking(move || -> Result<(PathBuf, String)> {
            let directory = log_path
                .parent()
                .context("daemon stderr path has no parent")?;
            let (diagnostics, exit) = launch_diagnostics(
                directory,
                launch_id.as_deref(),
                pid,
                started_at,
                &prior_daemon_logs,
            )?;
            let mut output = String::new();
            if let Some(path) = &diagnostics {
                output.push_str(&launch_log_tail(path, 0)?);
            }
            let stderr = launch_log_tail(&log_path, offset)?;
            if !stderr.is_empty() {
                if !output.is_empty() {
                    output.push_str("\nDaemon stderr:\n");
                }
                output.push_str(&stderr);
            }
            if let Some(exit) = exit {
                if !output.is_empty() {
                    output.push('\n');
                }
                output.push_str(&format_exit_reason(&exit));
            }
            Ok((diagnostics.unwrap_or(log_path), output))
        })
        .await;
        match output {
            Ok(Ok(output)) => output,
            Ok(Err(error)) => {
                tracing::warn!(%error, "could not read the daemon logs after a failed launch");
                (
                    fallback_path,
                    format!("could not read daemon logs: {error:#}"),
                )
            }
            Err(error) => {
                tracing::warn!(%error, "daemon log read task failed");
                (
                    fallback_path,
                    format!("daemon log read task failed: {error}"),
                )
            }
        }
    }

    fn failure(&self, reason: String, output: String, log_path: &Path) -> anyhow::Error {
        let error = if output.is_empty() {
            anyhow!("{reason}; it wrote nothing to {}", log_path.display())
        } else {
            anyhow!("{reason}; it reported:\n{output}")
        };
        error.context(format!(
            "start Mjolnir daemon; details are in {}",
            log_path.display()
        ))
    }
}

fn launch_diagnostics(
    directory: &Path,
    launch_id: Option<&str>,
    pid: u32,
    started_at: Option<chrono::DateTime<chrono::Utc>>,
    prior_daemon_logs: &HashSet<OsString>,
) -> Result<(Option<PathBuf>, Option<DaemonExitRecord>)> {
    let daemon_log_path = |directory: &Path, pid| {
        mj_client::logging::daemon_log_path_since(directory, pid, started_at, prior_daemon_logs)
    };

    if let Some(id) = launch_id {
        let path = daemon_launch_exit_record_path(&daemon_exits_dir(directory), id)?;
        if let Ok(record) = read_daemon_exit_record(&path)
            && record.launch_id.as_deref() == Some(id)
        {
            let log = match record.log_file.as_deref() {
                Some(name) => mj_client::logging::named_daemon_log(directory, name),
                None => daemon_log_path(directory, record.pid)?,
            };
            return Ok((log, Some(record)));
        }
        let sidecar = DataLayout::at(directory).daemon_launch_sidecar();
        if let Ok(bytes) = fs::read(sidecar)
            && let Ok(launch) = serde_json::from_slice::<mj_core::daemon_exit::DaemonLaunch>(&bytes)
            && launch.launch_id == id
        {
            let log = match launch.log_file.as_deref() {
                Some(name) => mj_client::logging::named_daemon_log(directory, name),
                None => daemon_log_path(directory, launch.pid)?,
            };
            return Ok((log, None));
        }
    }
    if pid == 0 {
        return Ok((None, None));
    }
    if launch_id.is_none() {
        if let Some(path) = daemon_log_path(directory, pid)? {
            return Ok((Some(path), None));
        }
        // Legacy records link the waiter PID to the daemon's log filename.
        if let Ok(entries) = fs::read_dir(daemon_exits_dir(directory)) {
            for entry in entries.flatten() {
                let path = entry.path();
                if path
                    .extension()
                    .is_some_and(|extension| extension == "json")
                    && !entry.file_name().as_encoded_bytes().starts_with(b".")
                    && entry.file_type().is_ok_and(|kind| kind.is_file())
                    && let Ok(record) = read_daemon_exit_record(&path)
                    && record.waiter_pid == Some(pid)
                {
                    let log = match record.log_file.as_deref() {
                        Some(name) => mj_client::logging::named_daemon_log(directory, name),
                        None => daemon_log_path(directory, record.pid)?,
                    };
                    return Ok((log, Some(record)));
                }
            }
        }
    }
    // A launch that is still starting has a child process and no exit record.
    let parent = sysinfo::Pid::from_u32(pid);
    let mut system = sysinfo::System::new();
    system.refresh_processes_specifics(
        sysinfo::ProcessesToUpdate::All,
        true,
        sysinfo::ProcessRefreshKind::new(),
    );
    for process in system.processes().values() {
        if process.parent() == Some(parent)
            && let Some(path) = daemon_log_path(directory, process.pid().as_u32())?
        {
            return Ok((Some(path), None));
        }
    }
    Ok((None, None))
}

fn launch_log_tail(path: &Path, offset: u64) -> Result<String> {
    use std::io::{Read, Seek, SeekFrom};
    let mut file =
        fs::File::open(path).with_context(|| format!("open daemon log {}", path.display()))?;
    // Keep both memory and failure messages bounded during a noisy startup.
    let start = offset.max(file.metadata()?.len().saturating_sub(64 * 1024));
    file.seek(SeekFrom::Start(start))?;
    let mut appended = Vec::new();
    file.take(64 * 1024).read_to_end(&mut appended)?;
    let text = String::from_utf8_lossy(&appended);
    let lines = text
        .lines()
        .filter(|line| !line.trim().is_empty())
        .collect::<Vec<_>>();
    Ok(lines[lines.len().saturating_sub(20)..].join("\n"))
}

fn daemon_launch_executable() -> Result<PathBuf> {
    // current_exe resolves the old pathname, which can disappear on upgrade.
    // Execute the running inode so the daemon also matches this client's protocol.
    #[cfg(target_os = "linux")]
    {
        Ok(PathBuf::from("/proc/self/exe"))
    }
    #[cfg(not(target_os = "linux"))]
    {
        std::env::current_exe().context("find current mj executable")
    }
}

#[cfg(any(target_os = "linux", target_os = "macos"))]
static DEVELOPMENT_DAEMON_REFRESH: tokio::sync::OnceCell<()> = tokio::sync::OnceCell::const_new();

#[cfg(any(target_os = "linux", target_os = "macos"))]
fn development_workers_changed_since(
    started: SystemTime,
    resolve: impl Fn(&str) -> Result<mj_controller::controller::WorkerBinaryAvailability>,
) -> Result<bool> {
    use mj_controller::controller::WorkerBinaryAvailability;

    for arch in ["aarch64", "x86_64"] {
        match resolve(arch) {
            Ok(WorkerBinaryAvailability::Local { path, .. }) => {
                let modified = fs::metadata(&path)
                    .and_then(|metadata| metadata.modified())
                    .with_context(|| format!("inspect development worker {}", path.display()))?;
                if modified > started {
                    return Ok(true);
                }
            }
            Ok(WorkerBinaryAvailability::Remote { .. }) => {}
            Err(error) => tracing::debug!(arch, %error, "development worker source is unavailable"),
        }
    }
    Ok(false)
}

async fn maybe_replace_stale_development_daemon(
    _startup: &StartLockHeld<'_>,
    _prepared: &mut PreparedDaemonLaunch,
    _cancelled: &mut Option<&AtomicBool>,
) -> Result<()> {
    if std::env::var_os(DEV_RESTART_STALE_DAEMON_ENV).is_none() {
        return Ok(());
    }
    #[cfg(any(target_os = "linux", target_os = "macos"))]
    DEVELOPMENT_DAEMON_REFRESH
        .get_or_try_init(|| async {
            let Ok(metadata) = read_metadata_any() else {
                return Ok(());
            };
            if ensure_supported_daemon_protocol(&metadata).is_err() {
                return Ok(());
            }
            // The variable makes this client authoritative over stale builds,
            // not over newer ones. Ordinary startup explains the kept daemon.
            let identity = run_cancellable(*_cancelled, async {
                Ok(daemon_identity_or_legacy(&metadata).await)
            })
            .await?;
            if daemon_build(&metadata, &identity.placement)?.daemon_is_newer() {
                return Ok(());
            }
            let started: SystemTime = chrono::DateTime::parse_from_rfc3339(&metadata.started_at)
                .context("parse development daemon start time")?
                .into();
            let placement = identity.placement.clone();
            let stale = run_cancellable(*_cancelled, async {
                mj_core::runtime::spawn_blocking(move || -> Result<bool> {
                    Ok(daemon_runs_this_build(&identity)? == Some(false)
                        || development_workers_changed_since(
                            started,
                            mj_controller::controller::worker_binary_prerequisite_for_arch,
                        )?)
                })
                .await
                .context("inspect development daemon task failed")?
            })
            .await?;
            if !stale {
                return Ok(());
            }
            startup_notice(format!(
                "Mjolnir daemon {} is using an older development build; restarting it.",
                metadata.pid
            ));
            run_cancellable(*_cancelled, async { Ok(()) }).await?;
            *_cancelled = None;
            replace_daemon(_startup, &metadata, &placement, _prepared).await
        })
        .await?;
    Ok(())
}

/// Automatic upgrades have no authority to cancel work, even when a daemon
/// is slow or temporarily unreachable. Explicit restart uses `stop_daemon`.
async fn replace_daemon(
    startup: &StartLockHeld<'_>,
    metadata: &DaemonMetadata,
    placement: &DaemonPlacement,
    prepared: &mut PreparedDaemonLaunch,
) -> Result<()> {
    replace_daemon_with_resolver(
        startup,
        metadata,
        placement,
        prepared,
        host_daemon_login_environment,
    )
    .await
}

async fn replace_daemon_with_resolver(
    startup: &StartLockHeld<'_>,
    metadata: &DaemonMetadata,
    placement: &DaemonPlacement,
    prepared: &mut PreparedDaemonLaunch,
    discover: impl FnOnce() -> Result<Option<mj_harness_install::login_environment::Environment>>
    + Send
    + 'static,
) -> Result<()> {
    mj_core::config::ensure_may_control_store(
        DataLayout::current().root(),
        &format!(
            "replace Mjolnir daemon {} (build {})",
            metadata.pid, metadata.build_version
        ),
    )?;
    ensure_config_loads(&mj_core::config::config_path(), "replaced")?;
    prepared.resolve(discover).await?;
    ensure_container_owner_recorded(startup, metadata, placement).await?;
    // The replacement daemon pins this build's worker sources before it can
    // serve; for a new build that is seconds of copying and hashing. Do it
    // while the old daemon drains, and wait for it before the launch so the
    // two never hash the same files at once.
    let warming = mj_core::runtime::spawn_blocking(|| {
        let started = Instant::now();
        (
            mj_controller::controller::warm_worker_binary_sources(),
            started.elapsed(),
        )
    });
    let handed_off = hand_off_daemon(metadata).await;
    match warming.await {
        Ok((Ok(()), took)) if took >= LOGGED_PHASE => tracing::info!(
            duration_ms = took.as_millis(),
            "pinned this build's worker sources during the handoff"
        ),
        Ok((Ok(()), _)) => {}
        // Startup pins the sources again and reports its own failure; this
        // one only says the head start was lost.
        Ok((Err(error), _)) => tracing::warn!(
            error = format!("{error:#}"),
            "could not pin this build's worker sources during the handoff"
        ),
        Err(error) => tracing::warn!(%error, "worker source pinning task failed"),
    }
    handed_off
}

/// Ask the daemon to hand off and follow it until it exits.
async fn hand_off_daemon(metadata: &DaemonMetadata) -> Result<()> {
    let asked = Instant::now();
    tracing::info!(
        pid = metadata.pid,
        build = %metadata.build_version,
        "asking the daemon to hand off to this build"
    );
    let outcome = ask_for_handoff(metadata).await?;
    tracing::info!(
        pid = metadata.pid,
        waited_ms = asked.elapsed().as_millis(),
        ?outcome,
        "daemon handoff admission finished"
    );
    match outcome {
        HandoffAskOutcome::Accepted => wait_for_daemon_release(metadata, STOP_TIMEOUT)
            .await
            .context("the daemon accepted the handoff but did not exit"),
        HandoffAskOutcome::Gone if metadata.pid == 0 => clear_exited_daemon(metadata),
        HandoffAskOutcome::Gone | HandoffAskOutcome::Replaced => Ok(()),
    }
}

#[derive(Debug)]
enum HandoffAskOutcome {
    Accepted,
    Gone,
    Replaced,
}

const HANDOFF_ASK_INTERVAL: Duration = Duration::from_millis(250);
const BLOCKER_PREWARM_LEAD: Duration = Duration::from_secs(1);

async fn ask_prepare_upgrade(metadata: &DaemonMetadata) -> Result<DaemonReply> {
    let mut client = DaemonClient::connect(metadata.clone()).await?;
    client.request_single(DaemonAction::PrepareUpgrade).await
}

async fn ask_for_handoff(metadata: &DaemonMetadata) -> Result<HandoffAskOutcome> {
    let ask = async {
        loop {
            match ask_prepare_upgrade(metadata).await {
                Ok(DaemonReply::Done) => return Ok(HandoffAskOutcome::Accepted),
                Ok(DaemonReply::UpgradePending) => {
                    tokio::time::sleep(HANDOFF_ASK_INTERVAL).await;
                }
                Ok(reply) => bail!("unexpected upgrade admission reply {reply:?}"),
                // PrepareUpgrade is idempotent on the daemon. A transient connect
                // or transport error may reflect concurrent teardown before the
                // store lock drops; keep retrying while `observe_owner` watches
                // for replacement or exit.
                Err(error) => {
                    tracing::debug!(%error, "automatic upgrade cannot establish safe handoff yet");
                    tokio::time::sleep(HANDOFF_ASK_INTERVAL).await;
                }
            }
        }
    };
    let observe_owner = async {
        loop {
            if let Some(outcome) = handoff_owner_change(metadata).await? {
                return Ok(outcome);
            }
            tokio::time::sleep(HANDOFF_ASK_INTERVAL).await;
        }
    };
    let notices = async {
        let mut blockers = PendingBlockers::default();
        let prewarm = START_NOTICE_DELAY.saturating_sub(BLOCKER_PREWARM_LEAD);
        tokio::time::sleep(prewarm).await;
        blockers.ensure_started(|| {
            let metadata = metadata.clone();
            async move { upgrade_blockers(&metadata).await }
        });
        tokio::time::sleep(START_NOTICE_DELAY - prewarm).await;
        loop {
            startup_notice(upgrade_wait_notice(
                blockers
                    .refresh(|| {
                        let metadata = metadata.clone();
                        async move { upgrade_blockers(&metadata).await }
                    })
                    .await,
            ));
            tokio::time::sleep(startup_notice_interval()).await;
        }
    };
    tokio::select! {
        biased;
        result = ask => result,
        result = observe_owner => result,
        _ = notices => unreachable!("the handoff notices do not end the wait"),
    }
}

async fn handoff_owner_change(metadata: &DaemonMetadata) -> Result<Option<HandoffAskOutcome>> {
    match probe_daemon_release(metadata).await? {
        DaemonRelease::Replaced => Ok(Some(HandoffAskOutcome::Replaced)),
        DaemonRelease::Exited => Ok(Some(HandoffAskOutcome::Gone)),
        DaemonRelease::StillOwned => Ok(None),
        DaemonRelease::Unknown(reason) => Err(anyhow!(reason)),
    }
}

// The caller holds the startup lock across the compare and removal.
fn clear_exited_daemon(metadata: &DaemonMetadata) -> Result<()> {
    let owner = if metadata.pid == 0 {
        matching_container_owner(metadata)?
    } else {
        None
    };
    if let Some(record) = &owner {
        remove_container_api_endpoint(record)?;
    }
    remove_matching_metadata(metadata)?;
    if let Some(record) = owner {
        remove_container_owner_if_matching(record.address, &record.token)?;
    }
    Ok(())
}

fn remove_container_api_endpoint(record: &ContainerDaemonRecord) -> Result<()> {
    let (Some(address), Some(token)) = (record.api_address, &record.api_token) else {
        return Ok(());
    };
    remove_api_endpoint_if_matching(|endpoint| {
        endpoint.pid == 0 && endpoint.address == address && &endpoint.token == token
    })
}

fn clear_container_owner(record: &ContainerDaemonRecord) -> Result<()> {
    remove_container_api_endpoint(record)?;
    remove_container_owner_if_matching(record.address, &record.token)
}

fn remove_matching_metadata(previous: &DaemonMetadata) -> Result<bool> {
    if !read_metadata_any().is_ok_and(|current| same_daemon_endpoint(&current, previous)) {
        return Ok(false);
    }
    let path = metadata_path();
    match fs::remove_file(&path) {
        Ok(()) => Ok(true),
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => Ok(false),
        Err(error) => Err(error).with_context(|| format!("remove {}", path.display())),
    }
}

async fn wait_for_daemon_release(metadata: &DaemonMetadata, timeout: Duration) -> Result<()> {
    let exited = tokio::time::timeout(timeout, async {
        loop {
            match probe_daemon_release(metadata).await? {
                DaemonRelease::Replaced => return Ok(false),
                DaemonRelease::Exited => return Ok(true),
                DaemonRelease::Unknown(reason) => bail!("{reason}"),
                DaemonRelease::StillOwned => tokio::time::sleep(RETRY_DELAY).await,
            }
        }
    })
    .await
    .with_context(|| {
        format!(
            "could not verify release of the Mjolnir daemon at {} within {}s",
            metadata.address,
            timeout.as_secs()
        )
    })??;
    if exited && metadata.pid == 0 {
        clear_exited_daemon(metadata)?;
    }
    Ok(())
}

/// The line shown while an automatic upgrade waits for the old daemon.
fn upgrade_wait_notice(blockers: Option<&[String]>) -> String {
    match blockers {
        Some(blockers) => format!(
            "Mjolnir upgrade is waiting for: {}; existing sessions remain available.",
            blockers.join(", ")
        ),
        None => "Mjolnir upgrade is waiting for ongoing work; existing sessions remain available."
            .to_owned(),
    }
}

/// A background observation scoped to one wait for the startup lock or handoff.
#[derive(Default)]
struct PendingBlockers {
    task: Option<tokio::task::JoinHandle<Option<Vec<String>>>>,
    latest: Option<Vec<String>>,
}

impl PendingBlockers {
    fn ensure_started<F>(&mut self, query: impl FnOnce() -> F)
    where
        F: Future<Output = Option<Vec<String>>> + Send + 'static,
    {
        if self.task.is_none() {
            self.task = Some(mj_core::runtime::spawn(query()));
        }
    }

    async fn refresh<F>(&mut self, query: impl FnOnce() -> F) -> Option<&[String]>
    where
        F: Future<Output = Option<Vec<String>>> + Send + 'static,
    {
        if self
            .task
            .as_ref()
            .is_some_and(tokio::task::JoinHandle::is_finished)
        {
            let task = self.task.take().expect("finished blockers query");
            self.latest = match task.await {
                Ok(labels) => labels,
                Err(error) => {
                    tracing::warn!(%error, "daemon upgrade blockers query failed");
                    None
                }
            };
        }
        self.ensure_started(query);
        self.latest.as_deref()
    }
}

impl Drop for PendingBlockers {
    fn drop(&mut self) {
        if let Some(task) = &self.task {
            task.abort();
        }
    }
}

/// Older daemons close the connection for an unknown action. With no labels,
/// the wait notice describes the handoff without naming any specific work.
async fn upgrade_blockers(metadata: &DaemonMetadata) -> Option<Vec<String>> {
    let mut client = DaemonClient::connect(metadata.clone()).await.ok()?;
    match client
        .request_single(DaemonAction::UpgradeBlockers)
        .await
        .ok()?
    {
        DaemonReply::UpgradeBlockers(labels) if !labels.is_empty() => Some(labels),
        _ => None,
    }
}

async fn ensure_container_owner_recorded(
    _startup: &StartLockHeld<'_>,
    metadata: &DaemonMetadata,
    placement: &DaemonPlacement,
) -> Result<()> {
    if metadata.pid != 0 {
        return Ok(());
    }
    let record = async {
        if matching_container_owner(metadata)?.is_some() {
            return Ok(());
        }
        let DaemonPlacement::Container {
            name,
            runtime: Some(runtime),
        } = placement
        else {
            bail!(missing_container_owner_reason(None));
        };
        let container_id = container::resolve_container_id(*runtime, name)
            .await?
            .with_context(|| format!("container {name} was not listed by the engine"))?;
        write_container_owner(&ContainerDaemonRecord {
            api_address: None,
            api_token: None,
            schema: CONTAINER_OWNER_SCHEMA,
            protocol_version: Some(metadata.protocol_version),
            runtime: *runtime,
            container_id,
            container_name: name.clone(),
            address: metadata.address,
            token: metadata.token.clone(),
            started_at: metadata.started_at.clone(),
        })
    };
    record.await.context(
        "The daemon was left running because its container owner record could not be established",
    )
}

#[derive(Clone, Copy)]
enum StopFallback {
    Graceful,
    Force,
    Restart,
}

/// Whether the configured daemon runs in a container, whose store lives in
/// the container's volume rather than in this data directory.
pub(crate) async fn daemon_configured_for_container() -> bool {
    load_daemon_config()
        .await
        .map(|daemon| daemon.runtime.engine().is_some())
        .unwrap_or(false)
}

/// The fence on this data directory's store, read without creating or
/// migrating anything.
pub(crate) async fn read_store_fence() -> Result<Option<mj_controller::database::StoreFenceRecord>>
{
    mj_core::runtime::spawn_blocking(mj_controller::database::read_configured_store_fence)
        .await
        .context("read store fence task failed")?
}

/// Refuse with [`mj_core::storage::StoreFenced`] when the store is fenced.
async fn ensure_store_not_fenced() -> Result<()> {
    match read_store_fence().await? {
        Some(fence) => Err(fence.refusal(DataLayout::current().root()).into()),
        None => Ok(()),
    }
}

/// What `mj daemon fence` did.
#[derive(Debug)]
pub(crate) struct FencedStore {
    pub fence: mj_controller::database::StoreFenceRecord,
    pub replaced: Option<mj_controller::database::StoreFenceRecord>,
    pub stopped_daemon: bool,
}

/// Stop the daemon and mark the store so no daemon starts on it.
///
/// The startup lock is held from before the stop until the fence row is
/// written. Every client that starts a daemon takes that lock first, so none
/// can start one in the gap between the stop and the fence: the gap does not
/// exist, rather than being narrow. A client that waited for the lock then
/// reads the fence and refuses instead of spawning.
pub(crate) async fn fence_store(destination: String, note: Option<String>) -> Result<FencedStore> {
    mj_core::config::ensure_may_control_store(
        DataLayout::current().root(),
        "fence the Mjolnir store",
    )?;
    // Checked here, before the daemon is stopped, so a bad argument changes nothing.
    ensure!(
        !destination.trim().is_empty(),
        "`mj daemon fence --to` needs a destination, such as the new host's name"
    );
    ensure!(
        !daemon_configured_for_container().await,
        "this instance runs its daemon in a container, so its store is in the container's volume \
         and `mj daemon fence` cannot mark it"
    );
    let startup = acquire_start_guard(DataLayout::current().daemon_start_lock()).await?;
    let stopped_daemon = stop_instance_holding(&startup, false).await?;
    let fenced = mj_core::runtime::spawn_blocking(move || {
        // The daemon has released the store; hold it while the row is written.
        let _store = ControllerStoreGuard::acquire()?;
        mj_controller::database::fence_configured_store(&destination, note.as_deref())
    })
    .await
    .context("fence store task failed")??;
    drop(startup);
    Ok(FencedStore {
        fence: fenced.0,
        replaced: fenced.1,
        stopped_daemon,
    })
}

/// Remove the fence, under the same locks as [`fence_store`]. Starts no
/// daemon. Returns the fence that was removed, or `None` if the store was not
/// fenced (in which case nothing is opened for writing).
pub(crate) async fn unfence_store() -> Result<Option<mj_controller::database::StoreFenceRecord>> {
    mj_core::config::ensure_may_control_store(
        DataLayout::current().root(),
        "unfence the Mjolnir store",
    )?;
    let startup = acquire_start_guard(DataLayout::current().daemon_start_lock()).await?;
    let removed = mj_core::runtime::spawn_blocking(|| {
        if mj_controller::database::read_configured_store_fence()?.is_none() {
            return Ok(None);
        }
        let _store = ControllerStoreGuard::acquire()?;
        mj_controller::database::unfence_configured_store()
    })
    .await
    .context("unfence store task failed")??;
    drop(startup);
    Ok(removed)
}

async fn stop_daemon(
    startup: &StartLockHeld<'_>,
    metadata: &DaemonMetadata,
    fallback: StopFallback,
    cancelled: Option<Arc<AtomicBool>>,
) -> Result<bool> {
    run_cancellable(cancelled.as_deref(), async { Ok(()) }).await?;
    if metadata.pid == 0 {
        return stop_daemon_inner(startup, metadata, fallback).await;
    }
    let launch = run_cancellable(cancelled.as_deref(), async {
        Ok(match DaemonClient::connect(metadata.clone()).await {
            Ok(client) => tokio::time::timeout(
                Duration::from_secs(2),
                ManagementClient::new(client).launch_identity(),
            )
            .await
            .ok()
            .and_then(Result::ok),
            Err(_) => None,
        }
        .filter(|answer| {
            answer
                .as_deref()
                .is_none_or(mj_core::daemon_exit::valid_launch_id)
        }))
    })
    .await?;
    run_cancellable(cancelled.as_deref(), async { Ok(()) }).await?;
    let result = stop_daemon_inner(startup, metadata, fallback).await;
    if matches!(fallback, StopFallback::Graceful) && result.is_err() {
        return result;
    }
    if result.is_ok() {
        let _ = tokio::time::timeout(STOP_TIMEOUT, async {
            while host_pid(metadata.pid) != HostPid::NotDaemon {
                tokio::time::sleep(RETRY_DELAY).await;
            }
        })
        .await;
    }
    if host_pid(metadata.pid) != HostPid::NotDaemon {
        match mj_core::daemon_launch::stop_after_signal(
            mj_core::daemon_launch::StopObservation::StillRunning,
        ) {
            mj_core::daemon_launch::StopDecision::ReportStillRunning => {
                let message = format!("daemon process {} is still running", metadata.pid);
                return match result {
                    Err(error) => Err(error.context(message)),
                    Ok(_) => bail!("{message}"),
                };
            }
            _ => unreachable!(),
        }
    }
    let stopped = result?;
    if let Some(Some(id)) = &launch {
        wait_for_exit_waiter(id, cancelled).await?;
    } else if stopped {
        let observation = if launch.is_none() {
            mj_core::daemon_launch::StopObservation::ExitedWithoutLaunch
        } else {
            mj_core::daemon_launch::StopObservation::ExitedWaiterGone
        };
        match mj_core::daemon_launch::stop_after_signal(observation) {
            mj_core::daemon_launch::StopDecision::ReportStoppedUnconfirmed => {
                eprintln!("daemon stopped; its exit waiter could not be confirmed")
            }
            mj_core::daemon_launch::StopDecision::ReportStopped => {}
            _ => unreachable!("daemon exit observation"),
        }
    }
    Ok(stopped)
}

async fn stop_daemon_inner(
    startup: &StartLockHeld<'_>,
    metadata: &DaemonMetadata,
    fallback: StopFallback,
) -> Result<bool> {
    let mut answering = false;
    let attempt = match DaemonClient::connect(metadata.clone()).await {
        Ok(mut client) => {
            // Capture ownership before sending Stop to a legacy container.
            let identity = if metadata.pid == 0
                && !matching_container_owner(metadata).is_ok_and(|record| record.is_some())
            {
                tokio::time::timeout(Duration::from_secs(2), request_daemon_identity(&mut client))
                    .await
                    .context("time out reading the legacy container daemon's identity")
                    .and_then(|identity| identity.map(Some))
            } else {
                Ok(None)
            };
            match identity {
                Ok(identity) => {
                    if let Some(identity) = identity {
                        answering = true;
                        ensure_container_owner_recorded(startup, metadata, &identity.placement)
                            .await?;
                    }
                    ManagementClient::new(client).stop().await
                }
                Err(error) => Err(error),
            }
        }
        Err(error) => Err(error),
    };
    let request_observation = match &attempt {
        Ok(()) => mj_core::daemon_launch::StopRequest::Accepted,
        Err(_) if matches!(fallback, StopFallback::Graceful) => {
            mj_core::daemon_launch::StopRequest::FailedGraceful
        }
        Err(_) => mj_core::daemon_launch::StopRequest::FailedForce,
    };
    let decision = mj_core::daemon_launch::stop_after_request(request_observation);
    let error = match (decision, attempt) {
        (mj_core::daemon_launch::StopRequestDecision::Drain, Ok(())) => {
            wait_for_daemon_release(metadata, STOP_DRAIN_TIMEOUT)
                .await
                .context("the daemon accepted the stop but its release could not be verified")?;
            return Ok(true);
        }
        (
            mj_core::daemon_launch::StopRequestDecision::Force
            | mj_core::daemon_launch::StopRequestDecision::Fail,
            Err(error),
        ) => error,
        _ => unreachable!("stop request observation"),
    };
    match probe_daemon_release(metadata).await? {
        DaemonRelease::Exited => {
            clear_exited_daemon(metadata)?;
            Ok(false)
        }
        DaemonRelease::Replaced => Ok(true),
        DaemonRelease::StillOwned if matches!(decision, mj_core::daemon_launch::StopRequestDecision::Force) => {
            signal_daemon(metadata).await?;
            Ok(true)
        }
        DaemonRelease::StillOwned => Err(error).context(
            "The Mjolnir daemon still owns its store and did not acknowledge the stop. Run `mj daemon stop --force` to stop it",
        ),
        DaemonRelease::Unknown(reason) => {
            if matches!(fallback, StopFallback::Force)
                && metadata.pid == 0
                && !answering
                && clear_unreachable_container_record(metadata).await?
            {
                return Ok(true);
            }
            Err(error).context(reason)
        }
    }
}

/// The caller holds the startup lock and has explicitly forced legacy recovery.
async fn clear_unreachable_container_record(metadata: &DaemonMetadata) -> Result<bool> {
    let owner = read_container_owner();
    let other_owner = owner.as_ref().ok().and_then(Option::as_ref);
    if other_owner.is_some_and(|record| record.matches(metadata)) {
        return Ok(false);
    }
    if matches!(
        tokio::time::timeout(Duration::from_secs(2), connect_ready_container(metadata)).await,
        Ok(Ok(_))
    ) {
        return Ok(false);
    }
    ensure!(
        remove_matching_metadata(metadata)?,
        "The daemon.json record changed while stopping the Mjolnir daemon. Run the stop command again."
    );
    remove_api_endpoint_if_matching(|endpoint| {
        endpoint.pid == 0
            && !other_owner.is_some_and(|record| {
                record.api_address == Some(endpoint.address)
                    && record.api_token.as_ref() == Some(&endpoint.token)
            })
    })?;
    eprintln!(
        "Cleared the stale container daemon record in {}.",
        metadata_path().display()
    );
    if owner.is_err() {
        clear_unreadable_container_owner()?;
    }
    Ok(true)
}

/// Stop the daemon `metadata` names after it did not answer a protocol
/// stop: SIGTERM on Unix, which every supported daemon handles as graceful
/// cancellation. Windows has no SIGTERM, and the daemon has no console to
/// receive Ctrl-Break, so it is terminated; its state is in the store and
/// its workers keep running, so the next daemon recovers it as after a crash.
async fn signal_daemon(metadata: &DaemonMetadata) -> Result<()> {
    if metadata.pid == 0 {
        let record = matching_container_owner(metadata)?.context(
            "the container daemon no longer has a matching daemon-container.json owner record",
        )?;
        // Forcing the container to stop also stops its workers.
        container::stop(record.runtime, &record.container_id).await?;
        return clear_exited_daemon(metadata);
    }
    if let DaemonPlacement::Container {
        name,
        runtime: Some(runtime),
    } = daemon_identity_or_legacy(metadata).await.placement
    {
        container::stop(runtime, &name).await?;
        return clear_exited_daemon(metadata);
    }
    #[cfg(unix)]
    if host_pid_is_daemon(metadata.pid)? {
        // SAFETY: the PID comes from owner-only daemon metadata and SIGTERM is
        // handled as graceful cancellation by every supported daemon.
        let result = unsafe { libc::kill(metadata.pid as libc::pid_t, libc::SIGTERM) };
        if result != 0 {
            let error = std::io::Error::last_os_error();
            if error.raw_os_error() != Some(libc::ESRCH) {
                return Err(error).context("stop superseded Mjolnir daemon");
            }
        }
    }
    #[cfg(windows)]
    {
        use windows_sys::Win32::Foundation::CloseHandle;
        use windows_sys::Win32::System::Threading::{
            OpenProcess, PROCESS_TERMINATE, TerminateProcess,
        };
        // Windows does not reuse a PID while a handle to its process is
        // open, so the process checked below is the one terminated.
        // SAFETY: OpenProcess takes no pointers; a null handle is checked.
        let handle = unsafe { OpenProcess(PROCESS_TERMINATE, 0, metadata.pid) };
        if handle.is_null() {
            let error = std::io::Error::last_os_error();
            if host_pid_is_daemon(metadata.pid)? {
                return Err(error).context("open superseded Mjolnir daemon");
            }
        } else {
            struct Handle(windows_sys::Win32::Foundation::HANDLE);
            impl Drop for Handle {
                fn drop(&mut self) {
                    // SAFETY: the handle came from OpenProcess and is closed once.
                    unsafe { CloseHandle(self.0) };
                }
            }
            let handle = Handle(handle);
            if host_pid_is_daemon(metadata.pid)? {
                // SAFETY: the handle is open with PROCESS_TERMINATE.
                if unsafe { TerminateProcess(handle.0, 1) } == 0 {
                    return Err(std::io::Error::last_os_error())
                        .context("stop superseded Mjolnir daemon");
                }
            }
        }
    }
    wait_for_daemon_release(metadata, STOP_TIMEOUT).await
}

/// What runs at a daemon's recorded PID, judged by its command line so a
/// reused PID cannot stand in for the daemon.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum HostPid {
    Daemon,
    /// Gone, or running something other than `mj daemon-run`.
    NotDaemon,
    /// The process exists but its command line cannot be read. A daemon in
    /// the middle of exiting looks like this on macOS and Windows: its
    /// arguments are gone before its PID is.
    Unreadable,
}

fn host_pid(pid: u32) -> HostPid {
    if !process_is_alive(pid) {
        return HostPid::NotDaemon;
    }
    let process_id = sysinfo::Pid::from_u32(pid);
    let mut system = sysinfo::System::new();
    // The command line is read only when the refresh asks for it.
    system.refresh_processes_specifics(
        sysinfo::ProcessesToUpdate::Some(&[process_id]),
        true,
        sysinfo::ProcessRefreshKind::new().with_cmd(sysinfo::UpdateKind::Always),
    );
    let command = system.process(process_id).map(sysinfo::Process::cmd);
    if let Some(command) = command.filter(|command| !command.is_empty()) {
        return if command
            .get(1)
            .is_some_and(|argument| argument == "daemon-run")
        {
            HostPid::Daemon
        } else {
            HostPid::NotDaemon
        };
    }
    if process_is_alive(pid) {
        HostPid::Unreadable
    } else {
        HostPid::NotDaemon
    }
}

/// Whether the daemon still runs at `pid`, for a caller about to signal it.
/// An unreadable command line is inconclusive, so it is an error here.
fn host_pid_is_daemon(pid: u32) -> Result<bool> {
    match host_pid(pid) {
        HostPid::Daemon => Ok(true),
        HostPid::NotDaemon => Ok(false),
        HostPid::Unreadable => {
            bail!("could not read the command line for Mjolnir daemon PID {pid}")
        }
    }
}

/// What the keep-alive last saw when it refreshed this client's presence.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum DaemonPresence {
    /// A daemon answered and knows this client is attached.
    Attached,
    /// No daemon answered. The string is the reason, for the person reading it.
    Missing(String),
    /// A newer installed daemon owns the instance. The terminal must preserve
    /// its local state and re-exec that build before reading the store again.
    Upgraded(UpgradeTarget),
}

/// The keep-alive task and what it reports about the daemon.
pub struct Attachment {
    pub task: tokio::task::JoinHandle<()>,
    pub presence: tokio::sync::watch::Receiver<DaemonPresence>,
}

const ATTACHMENT_REFRESH_DISPLAY_TIMEOUT: Duration = Duration::from_secs(5);

/// Keep this client's presence fresh in whatever daemon is running.
///
/// This is a two-second timer, not a user action, so it only ever reconnects.
/// It deliberately does not start a daemon: a timer cannot express the intent
/// to start one, and when the client's own executable has been replaced on
/// disk the daemon it would start runs code the user has already discarded.
/// That is exactly how a stopped daemon used to come back on an old build,
/// beating the restart that had just stopped it. When no daemon answers, the
/// surface says so and offers its explicit restart instead.
pub fn maintain_attachment(client_id: String, cancellation: CancellationToken) -> Attachment {
    let (presence_tx, presence) = tokio::sync::watch::channel(DaemonPresence::Attached);
    let task = mj_core::runtime::spawn(async move {
        let mut interval = tokio::time::interval(Duration::from_secs(2));
        interval.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
        loop {
            tokio::select! {
                _ = cancellation.cancelled() => return,
                _ = interval.tick() => {
                    let observed = tokio::select! {
                        _ = cancellation.cancelled() => return,
                        result = tokio::time::timeout(ATTACHMENT_REFRESH_DISPLAY_TIMEOUT, observe_attachment(&client_id)) => {
                            match result {
                                Ok(Ok(presence)) => presence,
                                result => {
                                    let reason = format!("could not refresh daemon attachment: {result:?}");
                                    tracing::warn!(%reason);
                                    DaemonPresence::Missing(reason)
                                }
                            }
                        }
                    };
                    // `send_if_modified` so a daemon that keeps answering does
                    // not wake the render loop every two seconds.
                    presence_tx.send_if_modified(|current| {
                        let changed = *current != observed;
                        if changed {
                            *current = observed;
                        }
                        changed
                    });
                }
            }
        }
    });
    Attachment { task, presence }
}

async fn observe_attachment(client_id: &str) -> Result<DaemonPresence> {
    if let Some(target) = upgraded_daemon_executable().await? {
        return Ok(DaemonPresence::Upgraded(target));
    }
    let attached = connect_existing()
        .await?
        .http()
        .await?
        .try_attach(client_id.to_owned())
        .await?;
    if attached {
        Ok(DaemonPresence::Attached)
    } else {
        Ok(DaemonPresence::Missing(
            "daemon upgrade handoff is in progress".into(),
        ))
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct UpgradeTarget {
    pub executable: PathBuf,
    pub generation: String,
}

/// Finish a one-shot command under the daemon's newer build, as a dashboard
/// does when an upgrade replaces its daemon. `args` name only what is left to
/// do, so nothing the command already did is repeated. Returns only when the
/// newer build could not be started.
pub(crate) fn continue_under_upgraded_build(
    target: &UpgradeTarget,
    args: &[String],
) -> anyhow::Error {
    tracing::info!(
        executable = %target.executable.display(),
        ?args,
        "continuing this command under the daemon's newer build"
    );
    eprintln!(
        "Mjolnir upgraded; continuing with {}.",
        target.executable.display()
    );
    let mut command = std::process::Command::new(&target.executable);
    command
        .args(args)
        .env("MJ_UPGRADE_DAEMON", &target.generation)
        .env("MJOLNIR_NO_UPDATE_CHECK", "1");
    #[cfg(unix)]
    {
        use std::os::unix::process::CommandExt;
        anyhow::Error::new(command.exec()).context(format!(
            "continue under the upgraded build {}",
            target.executable.display()
        ))
    }
    #[cfg(not(unix))]
    {
        match mj_core::subprocess::run_interactive(&mut command) {
            Ok(status) => std::process::exit(status.code().unwrap_or(1)),
            Err(error) => error.context(format!(
                "continue under the upgraded build {}",
                target.executable.display()
            )),
        }
    }
}

pub(crate) async fn upgraded_daemon_executable() -> Result<Option<UpgradeTarget>> {
    if connector::DaemonConnector::shared().await?.is_ssh() {
        return Ok(None);
    }
    let Ok(metadata) = read_metadata_any() else {
        return Ok(None);
    };
    let identity = daemon_identity_or_legacy(&metadata).await;
    let newer = daemon_build(&metadata, &identity.placement)?
        .release
        .is_gt();
    if !newer && metadata.protocol_version <= PROTOCOL_VERSION {
        return Ok(None);
    }
    // A container daemon runs the image's own executable; there is no local
    // file this client could continue under. The next command starts the
    // client's own build in the ordinary way.
    if identity.placement.container().is_some() {
        return Ok(None);
    }
    let generation = if identity.instance_id.is_empty() {
        format!("{}:{}", metadata.pid, metadata.started_at)
    } else {
        identity.instance_id.clone()
    };
    // Do not loop if another installer replaced the executable again during handoff.
    if std::env::var("MJ_UPGRADE_DAEMON").ok().as_deref() == Some(&generation) {
        return Ok(None);
    }
    let pid = metadata.pid;
    let executable = mj_core::runtime::spawn_blocking(move || process_executable_path(pid))
        .await
        .context("inspect upgraded daemon executable task failed")?;
    Ok(executable
        .filter(|path| path.is_file())
        .map(|executable| UpgradeTarget {
            executable,
            generation,
        }))
}

#[cfg(all(test, any(target_os = "linux", target_os = "macos")))]
mod tests {
    use super::*;
    use std::time::UNIX_EPOCH;

    async fn fake_daemon(pid: u32) -> (tokio::net::TcpListener, DaemonMetadata) {
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let metadata = DaemonMetadata {
            protocol_version: PROTOCOL_VERSION,
            pid,
            address: listener.local_addr().unwrap(),
            token: "lifecycle-test".into(),
            started_at: "test".into(),
            build_version: this_build().published(),
            instance_id: String::new(),
            placement: DaemonPlacement::Host,
        };
        (listener, metadata)
    }

    async fn answer(
        stream: &mut tokio::net::TcpStream,
        request: RequestEnvelope,
        result: std::result::Result<DaemonReply, String>,
    ) {
        write_frame(
            stream,
            &ResponseEnvelope {
                protocol_version: request.protocol_version,
                request_id: request.request_id,
                result,
            },
        )
        .await
        .unwrap();
    }

    #[tokio::test]
    async fn fenced_store_probe_does_not_wait_for_the_fence_owner() {
        const CHILD: &str = "MJ_TEST_BUSY_STORE_FENCE";
        const TEST: &str = "daemon::tests::fenced_store_probe_does_not_wait_for_the_fence_owner";
        if crate::test_support::rerun_in_isolated_child(CHILD, TEST) {
            return;
        }
        let fence = mj_core::file_lock::FileLock::acquire_blocking(
            &DataLayout::current().daemon_store_fence_lock(),
        )
        .unwrap();
        let result = tokio::time::timeout(Duration::from_secs(1), fenced_store_is_free()).await;
        drop(fence);
        assert!(!result.expect("busy fence probe blocked").unwrap());
    }

    #[tokio::test]
    async fn stopping_an_absent_daemon_does_not_create_store_identity() {
        const CHILD: &str = "MJ_TEST_STOP_ABSENT_IDENTITY";
        const TEST: &str =
            "daemon::tests::stopping_an_absent_daemon_does_not_create_store_identity";
        if crate::test_support::rerun_in_isolated_child(CHILD, TEST) {
            return;
        }
        let layout = DataLayout::current();
        assert!(!stop_instance(false).await.unwrap());
        assert!(!layout.instance_identity().exists());
        assert!(!layout.daemon_store_owner().exists());
        assert!(!layout.controller_lock().exists());
    }

    #[tokio::test]
    async fn fenced_store_probe_ignores_corrupt_identity_and_observes_owner() {
        const CHILD: &str = "MJ_TEST_PROBE_CORRUPT_IDENTITY";
        const TEST: &str =
            "daemon::tests::fenced_store_probe_ignores_corrupt_identity_and_observes_owner";
        if crate::test_support::rerun_in_isolated_child(CHILD, TEST) {
            return;
        }
        let layout = DataLayout::current();
        let identity = layout.instance_identity();
        fs::write(&identity, b"invalid identity").unwrap();
        fs::File::create(layout.controller_lock()).unwrap();
        assert!(fenced_store_is_free().await.unwrap());
        assert!(!stop_instance(false).await.unwrap());
        assert_eq!(fs::read(&identity).unwrap(), b"invalid identity");

        fs::remove_file(&identity).unwrap();
        let guard = ControllerStoreGuard::acquire().unwrap();
        fs::write(&identity, b"invalid identity").unwrap();
        assert!(!fenced_store_is_free().await.unwrap());
        drop(guard);
        assert!(fenced_store_is_free().await.unwrap());
        assert_eq!(fs::read(identity).unwrap(), b"invalid identity");
    }

    #[tokio::test]
    async fn fenced_probe_reads_and_validates_store_owner() {
        const CHILD: &str = "MJ_TEST_PROBE_STORE_OWNER";
        const TEST: &str = "daemon::tests::fenced_probe_reads_and_validates_store_owner";
        if crate::test_support::rerun_in_isolated_child(CHILD, TEST) {
            return;
        }
        let layout = DataLayout::current();
        assert_eq!(
            probe_fenced_store().await.unwrap(),
            FencedStoreProbe::Free {
                owner_launch_id: None
            }
        );
        assert!(!layout.daemon_store_owner().exists());
        let id = "a".repeat(64);
        fs::write(layout.daemon_store_owner(), format!("{id}\n")).unwrap();
        assert_eq!(
            probe_fenced_store().await.unwrap(),
            FencedStoreProbe::Free {
                owner_launch_id: Some(id)
            }
        );
        for invalid in [b"../bad".as_slice(), b"\xff".as_slice()] {
            fs::write(layout.daemon_store_owner(), invalid).unwrap();
            assert_eq!(
                probe_fenced_store().await.unwrap(),
                FencedStoreProbe::Free {
                    owner_launch_id: None
                }
            );
        }
        fs::remove_file(layout.daemon_store_owner()).unwrap();
        fs::create_dir(layout.daemon_store_owner()).unwrap();
        assert!(probe_fenced_store().await.is_err());
        assert!(stop_instance(false).await.is_err());
        assert!(fenced_store_is_free().await.unwrap());
    }

    // Hard-won: #1766: stop returned while the metadata-free daemon's waiter lived.
    #[tokio::test]
    async fn absent_stop_waits_for_store_owner_waiter() {
        const CHILD: &str = "MJ_TEST_STOP_OWNER_WAITER";
        const TEST: &str = "daemon::tests::absent_stop_waits_for_store_owner_waiter";
        if crate::test_support::rerun_in_isolated_child(CHILD, TEST) {
            return;
        }
        let layout = DataLayout::current();
        fs::create_dir_all(layout.daemon_launches_dir()).unwrap();
        let id = "a".repeat(64);
        fs::write(layout.daemon_store_owner(), &id).unwrap();
        let lock =
            mj_core::file_lock::FileLock::acquire_blocking(&layout.daemon_launch_waiter_lock(&id))
                .unwrap();
        let task = mj_core::runtime::spawn(async { stop_instance(false).await.unwrap() });
        tokio::time::sleep(Duration::from_millis(200)).await;
        assert!(!task.is_finished());
        drop(lock);
        assert!(
            !tokio::time::timeout(Duration::from_secs(5), task)
                .await
                .unwrap()
                .unwrap()
        );
        assert!(!layout.daemon_store_owner().exists());
    }

    // A direct `mj daemon-run` starting during the waiter wait must be
    // observed when stop rechecks store ownership after the waiter exits.
    #[tokio::test]
    async fn absent_stop_rechecks_store_ownership_after_waiter_exits() {
        const CHILD: &str = "MJ_TEST_STOP_RECHECKS_OWNER";
        const TEST: &str = "daemon::tests::absent_stop_rechecks_store_ownership_after_waiter_exits";
        if crate::test_support::rerun_in_isolated_child(CHILD, TEST) {
            return;
        }
        let layout = DataLayout::current();
        fs::create_dir_all(layout.daemon_launches_dir()).unwrap();
        let first_id = "a".repeat(64);
        let second_id = "b".repeat(64);
        fs::write(layout.daemon_store_owner(), &first_id).unwrap();
        let first_waiter = mj_core::file_lock::FileLock::acquire_blocking(
            &layout.daemon_launch_waiter_lock(&first_id),
        )
        .unwrap();
        let task = mj_core::runtime::spawn(async { stop_instance(false).await.unwrap() });
        tokio::time::sleep(Duration::from_millis(200)).await;
        assert!(!task.is_finished());

        // Simulate a direct daemon acquiring the store while stop waits on the first waiter.
        let second_store =
            mj_core::file_lock::FileLock::acquire_blocking(&layout.controller_lock()).unwrap();
        fs::write(layout.daemon_store_owner(), &second_id).unwrap();
        let second_waiter = mj_core::file_lock::FileLock::acquire_blocking(
            &layout.daemon_launch_waiter_lock(&second_id),
        )
        .unwrap();

        // First waiter exits: stop must NOT return absent while the second daemon holds the store.
        drop(first_waiter);
        tokio::time::sleep(Duration::from_millis(200)).await;
        assert!(
            !task.is_finished(),
            "stop returned absent while a new daemon owned the store"
        );

        // Second daemon releases the store, then its waiter exits.
        drop(second_store);
        tokio::time::sleep(Duration::from_millis(200)).await;
        assert!(
            !task.is_finished(),
            "stop returned before the replacement daemon's waiter exited"
        );
        drop(second_waiter);
        assert!(
            !tokio::time::timeout(Duration::from_secs(5), task)
                .await
                .unwrap()
                .unwrap()
        );
        assert!(!layout.daemon_store_owner().exists());
    }

    #[tokio::test]
    async fn exit_waiter_lock_wait_observes_caller_cancellation() {
        const CHILD: &str = "MJ_TEST_CANCEL_EXIT_WAITER";
        const TEST: &str = "daemon::tests::exit_waiter_lock_wait_observes_caller_cancellation";
        if crate::test_support::rerun_in_isolated_child(CHILD, TEST) {
            return;
        }
        let layout = DataLayout::current();
        fs::create_dir_all(layout.daemon_launches_dir()).unwrap();
        let id = "b".repeat(64);
        let waiter =
            mj_core::file_lock::FileLock::acquire_blocking(&layout.daemon_launch_waiter_lock(&id))
                .unwrap();
        let cancelled = Arc::new(AtomicBool::new(false));
        let wait = wait_for_exit_waiter(&id, Some(cancelled.clone()));
        tokio::pin!(wait);
        assert!(
            tokio::time::timeout(Duration::from_millis(200), &mut wait)
                .await
                .is_err()
        );
        cancelled.store(true, Ordering::Relaxed);
        let result = tokio::time::timeout(Duration::from_secs(2), wait)
            .await
            .expect("waiter did not observe cancellation");
        assert!(result.is_err());
        drop(waiter);
    }

    #[tokio::test]
    async fn queued_startup_lock_wait_observes_caller_cancellation() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("daemon-start.lock");
        let held = acquire_start_guard(path.clone()).await.unwrap();
        let cancelled = AtomicBool::new(false);
        let waiting = run_cancellable(Some(&cancelled), acquire_start_guard(path.clone()));
        tokio::pin!(waiting);
        assert!(
            tokio::time::timeout(Duration::from_millis(200), &mut waiting)
                .await
                .is_err()
        );
        cancelled.store(true, Ordering::Relaxed);
        let error = tokio::time::timeout(Duration::from_secs(2), waiting)
            .await
            .expect("startup lock wait did not observe cancellation")
            .unwrap_err();
        assert!(format!("{error:#}").contains("daemon restart cancelled"));
        drop(held);
        acquire_start_guard(path).await.unwrap();
    }

    #[tokio::test]
    async fn cancelled_restart_does_not_contact_or_lock_the_daemon() {
        const CHILD: &str = "MJ_TEST_CANCELLED_DAEMON_RESTART";
        const TEST: &str = "daemon::tests::cancelled_restart_does_not_contact_or_lock_the_daemon";
        if crate::test_support::rerun_in_isolated_child(CHILD, TEST) {
            return;
        }
        fs::write(mj_core::config::config_path(), "version = 1\n").unwrap();
        let (listener, metadata) = fake_daemon(u32::MAX).await;
        fs::write(metadata_path(), serde_json::to_vec(&metadata).unwrap()).unwrap();
        let error = restart_daemon_cancellable(Arc::new(AtomicBool::new(true)))
            .await
            .unwrap_err();
        assert!(format!("{error:#}").contains("daemon restart cancelled"));
        assert!(!DataLayout::current().daemon_start_lock().exists());
        assert!(
            tokio::time::timeout(Duration::from_millis(100), listener.accept())
                .await
                .is_err()
        );
    }

    #[tokio::test]
    async fn restart_cancelled_during_preparation_does_not_start_absent_daemon() {
        const CHILD: &str = "MJ_TEST_CANCEL_RESTART_PREPARATION";
        const TEST: &str =
            "daemon::tests::restart_cancelled_during_preparation_does_not_start_absent_daemon";
        if crate::test_support::rerun_in_isolated_child(CHILD, TEST) {
            return;
        }
        fs::write(mj_core::config::config_path(), "version = 1\n").unwrap();
        let cancelled = Arc::new(AtomicBool::new(false));
        let resolver_cancelled = cancelled.clone();
        let (entered, received) = std::sync::mpsc::channel();
        let restart = mj_core::runtime::spawn(restart_daemon_cancellable_with(
            cancelled.clone(),
            move || {
                entered.send(()).unwrap();
                let deadline = Instant::now() + Duration::from_secs(5);
                while !resolver_cancelled.load(Ordering::Relaxed) {
                    ensure!(Instant::now() < deadline, "test did not cancel preparation");
                    std::thread::sleep(Duration::from_millis(10));
                }
                Ok(None)
            },
        ));
        mj_core::runtime::spawn_blocking(move || received.recv_timeout(Duration::from_secs(5)))
            .await
            .unwrap()
            .expect("restart did not enter preparation");
        cancelled.store(true, Ordering::Relaxed);
        let error = tokio::time::timeout(Duration::from_secs(5), restart)
            .await
            .expect("restart did not stop after cancellation")
            .unwrap()
            .unwrap_err();
        assert!(format!("{error:#}").contains("daemon restart cancelled"));
        assert!(!DataLayout::current().daemon_json().exists());
        assert!(!DataLayout::current().daemon_launches_dir().exists());
    }

    #[tokio::test]
    async fn restart_preflight_times_out_when_unpublished_daemon_owns_store() {
        const CHILD: &str = "MJ_TEST_RESTART_PREFLIGHT_TIMEOUT";
        const TEST: &str =
            "daemon::tests::restart_preflight_times_out_when_unpublished_daemon_owns_store";
        if crate::test_support::rerun_in_isolated_child(CHILD, TEST) {
            return;
        }
        fs::write(mj_core::config::config_path(), "version = 1\n").unwrap();
        let store = ControllerStoreGuard::acquire().unwrap();
        let started = Instant::now();
        let error = tokio::time::timeout(
            STOP_TIMEOUT + Duration::from_secs(10),
            restart_daemon_cancellable_with(Arc::new(AtomicBool::new(false)), || Ok(None)),
        )
        .await
        .expect("preflight did not stop at the store-release deadline")
        .unwrap_err();
        assert!(started.elapsed() >= STOP_TIMEOUT);
        assert!(format!("{error:#}").contains(&format!(
            "controller store is still owned by another process after {}s; daemon startup was not attempted",
            STOP_TIMEOUT.as_secs()
        )));
        assert!(!DataLayout::current().daemon_json().exists());
        drop(store);
    }

    #[tokio::test]
    async fn restart_cancelled_while_unpublished_daemon_owns_store_does_not_launch() {
        const CHILD: &str = "MJ_TEST_CANCEL_RESTART_PREFLIGHT";
        const TEST: &str =
            "daemon::tests::restart_cancelled_while_unpublished_daemon_owns_store_does_not_launch";
        if crate::test_support::rerun_in_isolated_child(CHILD, TEST) {
            return;
        }
        fs::write(mj_core::config::config_path(), "version = 1\n").unwrap();
        let store = ControllerStoreGuard::acquire().unwrap();
        let cancelled = Arc::new(AtomicBool::new(false));
        let restart =
            mj_core::runtime::spawn(restart_daemon_cancellable_with(cancelled.clone(), || {
                Ok(None)
            }));
        let layout = DataLayout::current();
        tokio::time::timeout(Duration::from_secs(5), async {
            while !layout.daemon_launches_dir().exists() {
                tokio::time::sleep(Duration::from_millis(10)).await;
            }
        })
        .await
        .expect("restart did not enter store preflight");
        assert!(!restart.is_finished());
        cancelled.store(true, Ordering::Relaxed);
        let error = tokio::time::timeout(Duration::from_secs(2), restart)
            .await
            .expect("restart did not cancel its preflight")
            .unwrap()
            .unwrap_err();
        assert!(format!("{error:#}").contains("daemon restart cancelled"));
        assert!(!layout.daemon_json().exists());
        assert_eq!(
            fs::read_dir(layout.daemon_launches_dir()).unwrap().count(),
            0
        );
        drop(store);
    }

    #[tokio::test]
    async fn restart_cancels_when_daemon_becomes_unanswered_during_preflight() {
        const CHILD: &str = "MJ_TEST_CANCEL_UNANSWERED_PREFLIGHT";
        const TEST: &str =
            "daemon::tests::restart_cancels_when_daemon_becomes_unanswered_during_preflight";
        if crate::test_support::rerun_in_isolated_child(CHILD, TEST) {
            return;
        }
        fs::write(mj_core::config::config_path(), "version = 1\n").unwrap();
        let store = ControllerStoreGuard::acquire().unwrap();
        let cancelled = Arc::new(AtomicBool::new(false));
        let restart =
            mj_core::runtime::spawn(restart_daemon_cancellable_with(cancelled.clone(), || {
                Ok(None)
            }));
        let layout = DataLayout::current();
        tokio::time::timeout(Duration::from_secs(5), async {
            while !layout.daemon_launches_dir().exists() {
                tokio::time::sleep(Duration::from_millis(10)).await;
            }
        })
        .await
        .expect("restart did not enter store preflight");
        let (listener, metadata) = fake_daemon(std::process::id()).await;
        fs::write(metadata_path(), serde_json::to_vec(&metadata).unwrap()).unwrap();
        // A second Ping proves the first unanswered observation completed and
        // preflight returned to the discovery loop.
        for _ in 0..2 {
            let (mut stream, _) = tokio::time::timeout(Duration::from_secs(5), listener.accept())
                .await
                .expect("restart did not probe the unpublished daemon")
                .unwrap();
            let request: RequestEnvelope = read_frame(&mut stream).await.unwrap();
            assert!(matches!(request.action, DaemonAction::Ping));
        }
        assert!(!restart.is_finished());
        cancelled.store(true, Ordering::Relaxed);
        let error = tokio::time::timeout(Duration::from_secs(2), restart)
            .await
            .expect("restart did not cancel its unanswered-daemon wait")
            .unwrap()
            .unwrap_err();
        assert!(format!("{error:#}").contains("daemon restart cancelled"));
        assert_eq!(
            fs::read_dir(layout.daemon_launches_dir()).unwrap().count(),
            0
        );
        drop(store);
    }

    #[tokio::test]
    async fn stop_cancels_pending_launch_identity_without_sending_stop() {
        let (listener, metadata) = fake_daemon(std::process::id()).await;
        let cancelled = Arc::new(AtomicBool::new(false));
        let startup = StartLockHeld::already_held();
        let stop = stop_daemon(
            &startup,
            &metadata,
            StopFallback::Restart,
            Some(cancelled.clone()),
        );
        tokio::pin!(stop);
        let server = async {
            let (mut stream, _) = listener.accept().await.unwrap();
            let request: RequestEnvelope = read_frame(&mut stream).await.unwrap();
            assert!(matches!(request.action, DaemonAction::LaunchIdentity));
            cancelled.store(true, Ordering::Relaxed);
            tokio::time::timeout(Duration::from_millis(500), listener.accept()).await
        };
        let (result, extra_connection) = tokio::time::timeout(Duration::from_secs(1), async {
            tokio::join!(&mut stop, server)
        })
        .await
        .expect("stop did not cancel promptly");
        assert!(format!("{:#}", result.unwrap_err()).contains("daemon restart cancelled"));
        assert!(extra_connection.is_err(), "stop opened another connection");
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn stop_preserves_failure_when_daemon_still_running() {
        const CHILD: &str = "MJ_TEST_STOP_PRESERVES_FAILURE";
        const TEST: &str = "daemon::tests::stop_preserves_failure_when_daemon_still_running";
        if crate::test_support::rerun_in_isolated_child(CHILD, TEST) {
            return;
        }
        let layout = DataLayout::current();
        fs::write(layout.root().join("daemon-run"), "read line\n").unwrap();
        fs::write(layout.instance_identity(), b"invalid identity").unwrap();
        let mut child = tokio::process::Command::new("sh")
            .arg("daemon-run")
            .current_dir(layout.root())
            .stdin(std::process::Stdio::piped())
            .kill_on_drop(true)
            .spawn()
            .unwrap();
        let pid = child.id().unwrap();
        let (listener, metadata) = fake_daemon(pid).await;
        let server = mj_core::runtime::spawn(async move {
            let (mut stream, _) = listener.accept().await.unwrap();
            let request: RequestEnvelope = read_frame(&mut stream).await.unwrap();
            assert!(matches!(request.action, DaemonAction::LaunchIdentity));
            answer(&mut stream, request, Ok(DaemonReply::LaunchIdentity(None))).await;
            let (mut stream, _) = listener.accept().await.unwrap();
            let request: RequestEnvelope = read_frame(&mut stream).await.unwrap();
            assert!(matches!(request.action, DaemonAction::Stop));
            answer(&mut stream, request, Err("test stop refusal".into())).await;
        });
        let startup = StartLockHeld::already_held();
        let error = stop_daemon(&startup, &metadata, StopFallback::Restart, None)
            .await
            .unwrap_err();
        let message = format!("{error:#}");
        assert!(
            message.contains(&format!("daemon process {pid} is still running")),
            "{message}"
        );
        assert!(message.contains("test stop refusal"), "{message}");
        server.await.unwrap();
        child.kill().await.unwrap();
        child.wait().await.unwrap();
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn stop_waits_for_identified_waiter_when_daemon_exits_before_stop() {
        const CHILD: &str = "MJ_TEST_EXITED_DAEMON_WAITER";
        const TEST: &str =
            "daemon::tests::stop_waits_for_identified_waiter_when_daemon_exits_before_stop";
        if crate::test_support::rerun_in_isolated_child(CHILD, TEST) {
            return;
        }
        let id = "a".repeat(64);
        let layout = DataLayout::current();
        fs::create_dir_all(layout.daemon_launches_dir()).unwrap();
        let waiter =
            mj_core::file_lock::FileLock::acquire_blocking(&layout.daemon_launch_waiter_lock(&id))
                .unwrap();
        let (listener, metadata) = fake_daemon(u32::MAX).await;
        let server_id = id.clone();
        let mut server = mj_core::runtime::spawn(async move {
            let (mut stream, _) = listener.accept().await.unwrap();
            let request: RequestEnvelope = read_frame(&mut stream).await.unwrap();
            assert!(matches!(request.action, DaemonAction::LaunchIdentity));
            drop(listener);
            answer(
                &mut stream,
                request,
                Ok(DaemonReply::LaunchIdentity(Some(server_id))),
            )
            .await;
        });
        let startup = StartLockHeld::already_held();
        let stop = stop_daemon(&startup, &metadata, StopFallback::Graceful, None);
        tokio::pin!(stop);
        tokio::select! {
            result = &mut stop => panic!("stop returned before the launch reply: {result:?}"),
            result = &mut server => result.unwrap(),
        }
        assert!(
            tokio::time::timeout(Duration::from_millis(200), &mut stop)
                .await
                .is_err()
        );
        drop(waiter);
        assert!(
            !tokio::time::timeout(Duration::from_secs(5), stop)
                .await
                .unwrap()
                .unwrap()
        );
    }

    mod container_tests {
        use super::*;

        const CONTAINER_ID: &str = "test-container-id";
        const RUNTIME: DaemonRuntime = DaemonRuntime::Podman;

        fn fake_podman(child: &str, test: &str) -> bool {
            crate::test_support::rerun_in_isolated_child_with(child, test, |command, directory| {
                let tools = directory.join("bin");
                fs::create_dir(&tools).unwrap();
                mj_core::test_hooks::install_fake_command(
                    &tools,
                    "podman",
                    r#"
printf '%s\n' "$*" >> "$MJ_DATA_DIR/engine.calls"
state=$(cat "$MJ_DATA_DIR/engine.state")
id=test-container-id
[ ! -e "$MJ_DATA_DIR/engine.recreated" ] || id=recreated-container-id
case "$1" in
  image) printf 'test-image|%s\n' "$MJ_TEST_IMAGE_REVISION" ;;
  ps)
    if [ "$state" = "ps-error" ]; then
      echo 'simulated engine ps failure' >&2
      exit 125
    fi
    case "$*" in
      *--format={{.Names}}*) if [ "$state" = "inspect-error" ]; then echo predecessor; fi ;;
      *id=old-container-id*) ;;
      *id="$id"*) echo "$id" ;;
      *'name=^/?'*)
        # Podman matches names without a leading slash; require `^/?` so a
        # Docker-only `^/` filter fails the suite.
        filter=$(printf '%s\n' "$*" | sed -n 's/.*name=\^\/?\([^$]*\)\$.*/\1/p' | sed 's/\[\.\]/./g')
        [ -n "$filter" ] || exit 64
        if [ "$state" != removed ]; then printf '%s\t%s\n' "$id" "$filter"; fi ;;
      *) exit 64 ;;
    esac ;;
  inspect)
    [ "$2 $3" = "--format={{.State.Running}} $id" ] || exit 64
    case "$state" in
      inspect-error) echo 'No such container (simulated engine failure)' >&2; exit 125 ;;
      stopped) echo false ;;
      *) echo true ;;
    esac ;;
  top)
    [ "$2" = "$id" ] || exit 64
    case "$3" in
      args)
        printf 'COMMAND\nsleep infinity\n'
        case "$state" in
          daemon) echo '/opt/mjolnir/mj daemon-run' ;;
          legacy-idle) ;;
          *) printf 'hel worker\ncodex app-server\n' ;;
        esac ;;
      pid)
        printf 'PID\n1\n'
        [ "$state" = legacy-idle ] || printf '2\n3\n' ;;
      *) exit 64 ;;
    esac ;;
  start)
    [ "$2" = 'test-container-id' ] || exit 64
    echo worker > "$MJ_DATA_DIR/engine.state" ;;
  port)
    [ -z "$3" ] || exit 64
    printf '8787/tcp -> %s\n' "$(cat "$MJ_DATA_DIR/engine.endpoint")"
    case "$state" in
      legacy-idle|legacy-workers) ;;
      *)
        api=127.0.0.1:8788
        if [ -e "$MJ_DATA_DIR/engine.api-endpoint" ]; then
          api=$(cat "$MJ_DATA_DIR/engine.api-endpoint")
        fi
        printf '8788/tcp -> %s\n' "$api" ;;
    esac ;;
  rm)
    [ "$2 $3 $state" = '--force test-container-id legacy-idle' ] || exit 64
    echo removed > "$MJ_DATA_DIR/engine.state" ;;
  volume)
    [ "$2 $state" = 'create removed' ] || exit 64 ;;
  run)
    [ "$state" = removed ] || exit 64
    case "$*" in
      *--publish=127.0.0.1::8787*--publish=127.0.0.1::8788*) ;;
      *) exit 64 ;;
    esac
    touch "$MJ_DATA_DIR/engine.recreated"
    echo idle > "$MJ_DATA_DIR/engine.state" ;;
  exec)
    [ "$2" = '--detach' ] || exit 64
    [ -s "$MJ_DATA_DIR/daemon-container.json" ] || exit 65
    [ ! -e "$MJ_DATA_DIR/daemon.json" ] || exit 66
    printf '%s' "$MJ_DAEMON_TOKEN" > "$MJ_DATA_DIR/exec.token"
    printf '%s' "$MJ_DAEMON_API_TOKEN" > "$MJ_DATA_DIR/exec.api-token"
    echo daemon > "$MJ_DATA_DIR/engine.state" ;;
  stop)
    [ "$2" = 'test-container-id' ] || exit 64
    echo stopped > "$MJ_DATA_DIR/engine.state" ;;
  *) exit 64 ;;
esac
"#,
                );
                let paths = std::iter::once(tools)
                    .chain(std::env::split_paths(&std::env::var_os("PATH").unwrap()))
                    .collect::<Vec<_>>();
                let build = mj_core::worker_build::build_id();
                let (_, revision) = build.rsplit_once('+').expect("test build has a revision");
                command
                    .env("PATH", std::env::join_paths(paths).unwrap())
                    .env("MJ_TEST_IMAGE_REVISION", revision);
            })
        }

        fn engine_state(state: &str) {
            fs::write(DataLayout::current().root().join("engine.state"), state).unwrap();
        }

        fn calls() -> String {
            fs::read_to_string(DataLayout::current().root().join("engine.calls"))
                .unwrap_or_default()
        }

        async fn configure_container() -> Box<container::ContainerSpec> {
            fs::write(
                mj_core::config::config_path(),
                "version = 1\n[daemon]\nruntime = \"podman\"\n",
            )
            .unwrap();
            let config = load_daemon_config().await.unwrap();
            let ConfiguredPlacement::Container(spec) = resolve_placement(&config).await.unwrap()
            else {
                panic!("expected fake engine placement");
            };
            spec
        }

        fn owner(
            metadata: &DaemonMetadata,
            container_id: &str,
            name: &str,
        ) -> ContainerDaemonRecord {
            ContainerDaemonRecord {
                api_address: None,
                api_token: None,
                schema: CONTAINER_OWNER_SCHEMA,
                protocol_version: Some(metadata.protocol_version),
                runtime: RUNTIME,
                container_id: container_id.into(),
                container_name: name.into(),
                address: metadata.address,
                token: metadata.token.clone(),
                started_at: metadata.started_at.clone(),
            }
        }

        fn set_endpoint(listener: &tokio::net::TcpListener) {
            fs::write(
                DataLayout::current().root().join("engine.endpoint"),
                listener.local_addr().unwrap().to_string(),
            )
            .unwrap();
        }

        async fn serve_container_readiness(
            listener: &tokio::net::TcpListener,
            identity: DaemonIdentity,
        ) -> tokio::net::TcpStream {
            let (mut stream, _) = listener.accept().await.unwrap();
            let ping: RequestEnvelope = read_frame(&mut stream).await.unwrap();
            assert!(matches!(ping.action, DaemonAction::Ping));
            assert_eq!(ping.token, read_container_owner().unwrap().unwrap().token);
            answer(&mut stream, ping, Ok(DaemonReply::Pong)).await;
            let request: RequestEnvelope = read_frame(&mut stream).await.unwrap();
            assert!(matches!(request.action, DaemonAction::Identity));
            answer(&mut stream, request, Ok(DaemonReply::Identity(identity))).await;
            stream
        }

        #[tokio::test]
        async fn single_port_container_is_recreated_only_when_idle() {
            if fake_podman(
                "MJ_TEST_SINGLE_PORT_CONTAINER",
                "daemon::tests::container_tests::single_port_container_is_recreated_only_when_idle",
            ) {
                return;
            }
            for (state, pending, recreate) in [
                ("legacy-workers", false, false),
                ("legacy-idle", true, false),
                ("legacy-idle", false, true),
            ] {
                engine_state(state);
                fs::write(DataLayout::current().root().join("engine.calls"), "").unwrap();
                let spec = configure_container().await;
                let (listener, metadata) = fake_daemon(0).await;
                set_endpoint(&listener);
                if pending {
                    write_container_owner(&owner(&metadata, CONTAINER_ID, &spec.name)).unwrap();
                }
                let identity = DaemonIdentity {
                    instance_id: state.into(),
                    build_version: this_build().published(),
                    placement: DaemonPlacement::Container {
                        name: spec.name,
                        runtime: Some(RUNTIME),
                    },
                };
                let startup = acquire_start_guard(DataLayout::current().daemon_start_lock())
                    .await
                    .unwrap();
                let (opened, _stream) = tokio::time::timeout(Duration::from_secs(10), async {
                    tokio::join!(
                        connect_or_start_holding(&startup),
                        serve_container_readiness(&listener, identity),
                    )
                })
                .await
                .unwrap();
                opened.unwrap();
                let metadata = read_metadata_any().unwrap();
                let owner = read_container_owner().unwrap().unwrap();
                assert!(owner.matches(&metadata));
                if pending {
                    assert_eq!(owner.token, "lifecycle-test");
                }
                let calls = calls();
                assert_eq!(calls.contains("top test-container-id pid"), !pending);
                assert_eq!(calls.contains("rm --force test-container-id"), recreate);
                assert!(!calls.contains("stop test-container-id"));
                assert_eq!(
                    owner.container_id,
                    if recreate {
                        "recreated-container-id"
                    } else {
                        CONTAINER_ID
                    }
                );
                assert_eq!(
                    calls.contains("--env=MJ_DAEMON_API_LISTEN=0.0.0.0:8788"),
                    recreate
                );
                assert_eq!(calls.contains("--env=MJ_DAEMON_API_TOKEN"), recreate);
                if recreate {
                    let endpoint = read_api_endpoint().unwrap().unwrap();
                    assert_eq!(endpoint.instance_id, state);
                    assert_eq!(owner.api_address, Some(endpoint.address));
                    assert_eq!(owner.api_token, Some(endpoint.token));
                    assert!(calls.contains("recreated-container-id sh -c"));
                } else {
                    assert!(owner.api_address.is_none());
                    assert!(owner.api_token.is_none());
                    assert!(read_api_endpoint().unwrap().is_none());
                    assert!(calls.contains("test-container-id sh -c"));
                }
                clear_exited_daemon(&metadata).unwrap();
            }
        }

        // Hard-won: #1458: stale container metadata prevented relaunch after the daemon exited.
        #[tokio::test]
        async fn exited_container_daemons_relaunch_without_disrupting_workers() {
            if fake_podman(
                "MJ_TEST_RELAUNCH_CONTAINER",
                "daemon::tests::container_tests::exited_container_daemons_relaunch_without_disrupting_workers",
            ) {
                return;
            }
            mj_daemon::server::install_rustls_crypto_provider();
            engine_state("worker");
            let spec = configure_container().await;
            for (state, old_id) in [
                ("absent", "old-container-id"),
                ("stopped", CONTAINER_ID),
                ("worker", CONTAINER_ID),
            ] {
                engine_state(state);
                fs::write(DataLayout::current().root().join("engine.calls"), "").unwrap();
                let (old, metadata) = fake_daemon(0).await;
                let (ready, _) = fake_daemon(0).await;
                let api = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
                let api_address = api.local_addr().unwrap();
                fs::write(
                    DataLayout::current().root().join("engine.api-endpoint"),
                    api_address.to_string(),
                )
                .unwrap();
                let api_task = mj_core::runtime::spawn(async move {
                    let router = axum::Router::new().route(
                        "/api/v1/sessions",
                        axum::routing::get(|| async {
                            (
                                axum::http::StatusCode::UNAUTHORIZED,
                                [(
                                    mj_daemon::server::api::API_VERSION_HEADER,
                                    mj_daemon::server::api::API_VERSION,
                                )],
                            )
                        }),
                    );
                    axum::serve(api, router).await.unwrap();
                });
                drop(old);
                set_endpoint(&ready);
                write_launcher_metadata(&metadata).unwrap();
                write_container_owner(&owner(&metadata, old_id, &spec.name)).unwrap();
                assert!(matches!(
                    probe_daemon_release(&metadata).await.unwrap(),
                    DaemonRelease::Exited
                ));

                let startup = acquire_start_guard(DataLayout::current().daemon_start_lock())
                    .await
                    .unwrap();
                let identity = DaemonIdentity {
                    instance_id: "replacement".into(),
                    build_version: this_build().published(),
                    placement: DaemonPlacement::Container {
                        name: spec.name.clone(),
                        runtime: Some(RUNTIME),
                    },
                };
                let peer = serve_container_readiness(&ready, identity.clone());
                let check = async {
                    let mut client = connect_or_start_holding(&startup).await.unwrap();
                    crate::api_client::ApiClient::connect_to(&mut client, &identity)
                        .await
                        .unwrap();
                    let stale = DaemonIdentity {
                        instance_id: "old".into(),
                        ..identity.clone()
                    };
                    let error = crate::api_client::ApiClient::connect_to(&mut client, &stale)
                        .await
                        .err()
                        .unwrap();
                    assert!(format!("{error:#}").contains("restart the daemon"));
                };
                tokio::time::timeout(Duration::from_secs(10), async {
                    tokio::join!(check, peer);
                })
                .await
                .unwrap();
                let published = read_metadata_any().unwrap();
                let record = read_container_owner().unwrap().unwrap();
                assert_eq!(published.address, ready.local_addr().unwrap());
                assert_ne!(metadata.token, published.token);
                assert!(record.matches(&published));
                let calls = calls();
                assert_eq!(
                    calls
                        .lines()
                        .filter(|call| call.starts_with("exec --detach"))
                        .count(),
                    1,
                    "{calls}"
                );
                assert!(
                    !calls
                        .lines()
                        .any(|call| call.starts_with("stop ") || call.starts_with("rm ")),
                    "{calls}"
                );
                assert_eq!(
                    calls.contains("start test-container-id"),
                    state == "stopped",
                    "{calls}"
                );
                let mut endpoint = read_api_endpoint().unwrap().unwrap();
                assert_eq!(endpoint.address, api_address);
                assert_eq!(endpoint.instance_id, identity.instance_id);
                assert_eq!(endpoint.pid, 0);
                assert_eq!(record.api_token.as_deref(), Some(endpoint.token.as_str()));
                assert_eq!(
                    fs::read_to_string(DataLayout::current().root().join("exec.api-token"))
                        .unwrap(),
                    endpoint.token
                );
                let preserve = state == "worker";
                if preserve {
                    endpoint.token = "another-owner".into();
                    write_api_endpoint(&endpoint).unwrap();
                }
                clear_exited_daemon(&published).unwrap();
                assert_eq!(read_api_endpoint().unwrap().is_some(), preserve);
                api_task.abort();
            }
        }

        // Hard-won: #1568: a container's hung RPC was treated as released ownership.
        #[tokio::test]
        async fn silent_container_endpoint_retains_ownership_and_blocks_relaunch() {
            if fake_podman(
                "MJ_TEST_SILENT_CONTAINER",
                "daemon::tests::container_tests::silent_container_endpoint_retains_ownership_and_blocks_relaunch",
            ) {
                return;
            }
            engine_state("daemon");
            let spec = configure_container().await;
            let (_listener, metadata) = fake_daemon(0).await;
            write_launcher_metadata(&metadata).unwrap();
            write_container_owner(&owner(&metadata, CONTAINER_ID, &spec.name)).unwrap();
            assert!(matches!(
                probe_daemon_release(&metadata).await.unwrap(),
                DaemonRelease::StillOwned
            ));
            assert!(matches!(
                decide_existing_daemon().await.unwrap(),
                ExistingDaemon::Unanswered(_)
            ));
            let startup = acquire_start_guard(DataLayout::current().daemon_start_lock())
                .await
                .unwrap();
            assert!(
                tokio::time::timeout(Duration::from_secs(3), connect_or_start_holding(&startup))
                    .await
                    .is_err()
            );
            assert!(!calls().contains("exec --detach"));
            assert!(read_container_owner().unwrap().unwrap().matches(&metadata));
        }

        // Hard-won: #1458: a failed container inspect was treated as an idle predecessor.
        #[tokio::test]
        async fn engine_and_owner_record_errors_fail_closed() {
            if fake_podman(
                "MJ_TEST_CONTAINER_PROBE_FAILURE",
                "daemon::tests::container_tests::engine_and_owner_record_errors_fail_closed",
            ) {
                return;
            }
            engine_state("inspect-error");
            let spec = configure_container().await;
            let (listener, metadata) = fake_daemon(0).await;
            drop(listener);
            write_launcher_metadata(&metadata).unwrap();
            let record = owner(&metadata, CONTAINER_ID, &spec.name);
            write_container_owner(&record).unwrap();
            let DaemonRelease::Unknown(reason) = probe_daemon_release(&metadata).await.unwrap()
            else {
                panic!("inspect error must leave ownership unknown");
            };
            assert!(reason.contains("simulated engine failure"), "{reason}");

            write_container_owner(&ContainerDaemonRecord {
                token: "unbound".into(),
                ..record.clone()
            })
            .unwrap();
            let DaemonRelease::Unknown(reason) = probe_daemon_release(&metadata).await.unwrap()
            else {
                panic!("record for another token must leave ownership unknown");
            };
            assert!(
                reason.contains("without a matching daemon-container.json"),
                "{reason}"
            );

            fs::write(container_owner_path(), b"{").unwrap();
            let DaemonRelease::Unknown(reason) = probe_daemon_release(&metadata).await.unwrap()
            else {
                panic!("corrupt record must leave ownership unknown");
            };
            assert!(reason.contains("parse "), "{reason}");
            fs::remove_file(metadata_path()).unwrap();
            let Err(error) = decide_existing_daemon().await else {
                panic!("startup ignored an unreadable unpublished owner");
            };
            assert!(format!("{error:#}").contains("daemon-container.json"));

            fs::remove_file(container_owner_path()).unwrap();
            let startup = acquire_start_guard(DataLayout::current().daemon_start_lock())
                .await
                .unwrap();
            let Err(error) = connect_or_start_holding(&startup).await else {
                panic!("startup ignored the predecessor's inspect error");
            };
            assert!(format!("{error:#}").contains("simulated engine failure"));
            assert!(
                !calls()
                    .lines()
                    .any(|call| call.starts_with("rm ") || call.starts_with("exec "))
            );
        }

        // Hard-won: #1458: a launcher crash stranded an unpublished running daemon.
        #[tokio::test]
        async fn successor_adopts_a_container_after_the_launcher_loses_its_lock() {
            if fake_podman(
                "MJ_TEST_ADOPT_CONTAINER",
                "daemon::tests::container_tests::successor_adopts_a_container_after_the_launcher_loses_its_lock",
            ) {
                return;
            }
            engine_state("worker");
            let spec = configure_container().await;
            let (listener, _) = fake_daemon(0).await;
            set_endpoint(&listener);
            let lock = DataLayout::current().daemon_start_lock();
            let launcher = acquire_start_guard(lock.clone()).await.unwrap();
            let launch = container::launch(&spec, None).await.unwrap();
            assert!(!metadata_path().exists());
            drop(launcher);
            assert!(matches!(
                decide_existing_daemon().await.unwrap(),
                ExistingDaemon::PendingContainer(record) if record.matches(&launch.metadata)
            ));
            assert!(!metadata_path().exists());
            fs::write(metadata_path(), b"{").unwrap();
            assert!(matches!(
                decide_existing_daemon().await.unwrap(),
                ExistingDaemon::PendingContainer(record) if record.matches(&launch.metadata)
            ));
            assert_eq!(fs::read(metadata_path()).unwrap(), b"{");
            fs::remove_file(metadata_path()).unwrap();

            let identity = DaemonIdentity {
                instance_id: "adopted".into(),
                build_version: "999.0.0".into(),
                placement: launch.metadata.placement.clone(),
            };
            let peer = async {
                assert!(!metadata_path().exists());
                serve_container_readiness(&listener, identity.clone()).await;
                // The published record now goes back through build/placement discovery.
                serve_container_readiness(&listener, identity).await;
            };
            let (opened, ()) = tokio::time::timeout(Duration::from_secs(10), async {
                tokio::join!(connect_or_start_local(), peer)
            })
            .await
            .unwrap();
            opened.unwrap();
            let published = read_metadata_any().unwrap();
            assert!(same_daemon_endpoint(&published, &launch.metadata));
            assert_eq!(published.build_version, "999.0.0");
            let endpoint = read_api_endpoint().unwrap().unwrap();
            assert_eq!(endpoint.instance_id, "adopted");
            assert_eq!(Some(endpoint.address), launch.api_address);
            assert_eq!(Some(endpoint.token), launch.api_token);
            assert_eq!(
                calls()
                    .lines()
                    .filter(|call| call.starts_with("exec --detach"))
                    .count(),
                1
            );
        }

        #[tokio::test]
        async fn retry_reuses_credentials_of_an_interrupted_container_exec() {
            if fake_podman(
                "MJ_TEST_RETRY_CONTAINER_EXEC",
                "daemon::tests::container_tests::retry_reuses_credentials_of_an_interrupted_container_exec",
            ) {
                return;
            }
            engine_state("worker");
            let spec = configure_container().await;
            let (listener, metadata) = fake_daemon(0).await;
            let prior = ContainerDaemonRecord {
                api_address: Some("127.0.0.1:8788".parse().unwrap()),
                api_token: Some("prior-http-token".into()),
                ..owner(&metadata, CONTAINER_ID, &spec.name)
            };
            set_endpoint(&listener);
            write_container_owner(&prior).unwrap();
            assert!(!metadata_path().exists());
            assert_eq!(
                container::probe_container_daemon(RUNTIME, CONTAINER_ID).await,
                container::ContainerDaemonStatus::Exited {
                    container_running: true
                }
            );
            // Stopping an apparently exited pending launch while the container
            // still runs must keep its credentials so a delayed exec cannot
            // become orphaned or split from a retry.
            assert!(!stop_instance(false).await.unwrap());
            assert_eq!(read_container_owner().unwrap().as_ref(), Some(&prior));

            // Explicit --force must stop the running container to prevent a
            // delayed exec from starting after stop reports success.
            assert!(stop_instance(true).await.unwrap());
            assert!(calls().contains("stop test-container-id"));
            assert!(!container_owner_path().exists());

            // Restore the running container + pending owner for the retry check.
            engine_state("worker");
            write_container_owner(&prior).unwrap();

            let peer = async {
                let (mut stream, _) = listener.accept().await.unwrap();
                let ping: RequestEnvelope = read_frame(&mut stream).await.unwrap();
                assert!(matches!(ping.action, DaemonAction::Ping));
                // The delayed first exec wins the store lock. Only its original
                // token authenticates, regardless of what the retry wrote.
                assert_eq!(ping.token, prior.token);
                assert_eq!(
                    fs::read_to_string(DataLayout::current().root().join("exec.token")).unwrap(),
                    prior.token
                );
                let record = read_container_owner().unwrap().unwrap();
                assert_eq!(record.token, prior.token);
                assert_eq!(record.api_token, prior.api_token);
                let api_token =
                    fs::read_to_string(DataLayout::current().root().join("exec.api-token"))
                        .unwrap();
                assert_eq!(Some(&api_token), prior.api_token.as_ref());
                assert!(!calls().contains(&api_token));
                answer(&mut stream, ping, Ok(DaemonReply::Pong)).await;
                let request: RequestEnvelope = read_frame(&mut stream).await.unwrap();
                assert!(matches!(request.action, DaemonAction::Identity));
                answer(
                    &mut stream,
                    request,
                    Ok(DaemonReply::Identity(DaemonIdentity {
                        instance_id: "retried".into(),
                        build_version: this_build().published(),
                        placement: metadata.placement.clone(),
                    })),
                )
                .await;
            };
            let startup = acquire_start_guard(DataLayout::current().daemon_start_lock())
                .await
                .unwrap();
            let (connected, ()) = tokio::time::timeout(Duration::from_secs(10), async {
                tokio::join!(connect_or_start_holding(&startup), peer)
            })
            .await
            .unwrap();
            connected.unwrap();
            assert!(prior.matches(&read_metadata_any().unwrap()));
        }

        #[tokio::test]
        async fn failing_to_record_legacy_container_owner_leaves_daemon_running() {
            if fake_podman(
                "MJ_TEST_LEGACY_OWNER_REQUIRED",
                "daemon::tests::container_tests::failing_to_record_legacy_container_owner_leaves_daemon_running",
            ) {
                return;
            }
            engine_state("worker");
            let spec = configure_container().await;
            let (listener, metadata) = fake_daemon(0).await;
            let identity = DaemonIdentity {
                instance_id: "legacy-container".into(),
                build_version: metadata.build_version.clone(),
                placement: DaemonPlacement::Container {
                    name: spec.name,
                    runtime: Some(RUNTIME),
                },
            };
            write_launcher_metadata(&metadata).unwrap();
            engine_state("ps-error");
            let startup = acquire_start_guard(DataLayout::current().daemon_start_lock())
                .await
                .unwrap();
            let error = tokio::time::timeout(
                Duration::from_secs(5),
                replace_daemon(
                    &StartLockHeld::from(&startup),
                    &metadata,
                    &identity.placement,
                    &mut PreparedDaemonLaunch::default(),
                ),
            )
            .await
            .unwrap()
            .unwrap_err();
            assert!(format!("{error:#}").contains("simulated engine ps failure"));
            assert!(
                tokio::time::timeout(Duration::from_millis(100), listener.accept())
                    .await
                    .is_err()
            );
            drop(startup);

            for force in [false, true] {
                let peer = async {
                    let (mut stream, _) = listener.accept().await.unwrap();
                    let request: RequestEnvelope = read_frame(&mut stream).await.unwrap();
                    assert!(matches!(request.action, DaemonAction::Identity));
                    answer(
                        &mut stream,
                        request,
                        Ok(DaemonReply::Identity(identity.clone())),
                    )
                    .await;
                    use tokio::io::AsyncReadExt;
                    assert_eq!(
                        stream.read(&mut [0]).await.unwrap(),
                        0,
                        "client sent Stop after seeding failed"
                    );
                };
                let (stopped, ()) = tokio::time::timeout(Duration::from_secs(5), async {
                    tokio::join!(stop_instance(force), peer)
                })
                .await
                .unwrap();
                let error = format!("{:#}", stopped.unwrap_err());
                assert!(error.contains("left running"), "{error}");
                assert!(error.contains("simulated engine ps failure"), "{error}");
            }
            assert!(same_daemon_endpoint(
                &read_metadata_any().unwrap(),
                &metadata
            ));
            assert!(!container_owner_path().exists());
            assert!(!calls().lines().any(|call| call.starts_with("stop ")));
        }

        #[tokio::test]
        async fn force_stop_removes_unreadable_owner_but_preserves_valid_owner_on_engine_failure() {
            if fake_podman(
                "MJ_TEST_CLEAR_UNREADABLE_CONTAINER_OWNER",
                "daemon::tests::container_tests::force_stop_removes_unreadable_owner_but_preserves_valid_owner_on_engine_failure",
            ) {
                return;
            }
            let (listener, metadata) = fake_daemon(0).await;
            drop(listener);
            for published in [false, true] {
                fs::write(container_owner_path(), b"{").unwrap();
                if published {
                    write_launcher_metadata(&metadata).unwrap();
                }
                let Err(discovery) = decide_existing_daemon().await else {
                    panic!("discovery accepted an unreadable owner");
                };
                for error in [discovery, stop_instance(false).await.unwrap_err()] {
                    let error = format!("{error:#}");
                    assert!(error.contains("daemon-container.json"), "{error}");
                    assert!(error.contains("mj daemon stop --force"), "{error}");
                }
                assert_eq!(metadata_path().exists(), published);
                assert!(container_owner_path().exists());
                assert!(stop_instance(true).await.unwrap());
                assert!(!metadata_path().exists());
                assert!(!container_owner_path().exists());
                assert!(matches!(
                    decide_existing_daemon().await.unwrap(),
                    ExistingDaemon::Absent
                ));
            }

            engine_state("ps-error");
            write_launcher_metadata(&metadata).unwrap();
            let record = owner(&metadata, CONTAINER_ID, "daemon");
            write_container_owner(&record).unwrap();
            let error = format!("{:#}", stop_instance(true).await.unwrap_err());
            assert!(error.contains("simulated engine ps failure"), "{error}");
            assert!(record.matches(&read_metadata_any().unwrap()));
            assert_eq!(read_container_owner().unwrap(), Some(record));
            assert!(!calls().lines().any(|call| call.starts_with("stop ")));
        }

        // Hard-won: #1568: stop treated a container's closed socket as released ownership.
        #[tokio::test]
        async fn legacy_container_stop_refuses_silence_and_seeds_an_answering_owner() {
            if fake_podman(
                "MJ_TEST_LEGACY_CONTAINER_STOP",
                "daemon::tests::container_tests::legacy_container_stop_refuses_silence_and_seeds_an_answering_owner",
            ) {
                return;
            }
            let (listener, metadata) = fake_daemon(0).await;
            drop(listener);
            write_launcher_metadata(&metadata).unwrap();
            let Err(discovery) = decide_existing_daemon().await else {
                panic!("discovery allowed an untracked container");
            };
            for error in [
                discovery,
                ask_for_handoff(&metadata).await.unwrap_err(),
                stop_instance(false).await.unwrap_err(),
            ] {
                assert!(
                    format!("{error:#}").contains("mj daemon stop --force"),
                    "{error:#}"
                );
            }
            assert!(metadata_path().exists());
            assert!(stop_instance(true).await.unwrap());
            assert!(!metadata_path().exists());

            engine_state("daemon");
            let spec = configure_container().await;
            let (listener, metadata) = fake_daemon(0).await;
            write_launcher_metadata(&metadata).unwrap();
            let peer = async {
                let (mut stream, _) = listener.accept().await.unwrap();
                let request: RequestEnvelope = read_frame(&mut stream).await.unwrap();
                assert!(matches!(request.action, DaemonAction::Identity));
                let identity = DaemonIdentity {
                    instance_id: "legacy-container".into(),
                    build_version: metadata.build_version.clone(),
                    placement: DaemonPlacement::Container {
                        name: spec.name,
                        runtime: Some(RUNTIME),
                    },
                };
                answer(&mut stream, request, Ok(DaemonReply::Identity(identity))).await;
                let request: RequestEnvelope = read_frame(&mut stream).await.unwrap();
                assert!(matches!(request.action, DaemonAction::Stop));
                let record = read_container_owner().unwrap().unwrap();
                assert!(record.matches(&metadata));
                assert_eq!(record.container_id, CONTAINER_ID);
                answer(&mut stream, request, Ok(DaemonReply::Done)).await;
                drop(stream);
                drop(listener);
                // The endpoint goes away before the daemon process, as in
                // real teardown. Wait until the client observes that process.
                while !calls().contains("top test-container-id args") {
                    tokio::time::sleep(Duration::from_millis(10)).await;
                }
                assert!(metadata_path().exists());
                assert!(container_owner_path().exists());
                engine_state("worker");
            };
            let (stopped, ()) = tokio::time::timeout(Duration::from_secs(10), async {
                tokio::join!(stop_instance(true), peer)
            })
            .await
            .unwrap();
            assert!(stopped.unwrap());
            assert!(!calls().contains("stop test-container-id"));
            assert!(!metadata_path().exists());
            assert!(!container_owner_path().exists());
        }
    }

    // Hard-won: #1568: readiness dropped a slow Ping before it could return Pong.
    #[tokio::test]
    async fn startup_announces_while_a_ping_is_still_pending() {
        use std::cell::Cell;

        let (listener, metadata) = fake_daemon(std::process::id()).await;
        let announced = Cell::new(None);
        let readiness = wait_for_ready_daemon(
            || async { true },
            || async {
                let mut client = DaemonClient::connect(metadata.clone()).await?;
                ping_daemon(&mut client).await
            },
            |waited| announced.set(Some(waited)),
        );
        let peer = async {
            // Keep the clock unpaused during real loopback TCP connect and frame
            // exchange so Tokio's paused auto-advance cannot fire Connect's 1s
            // timeout while the kernel completes the handshake.
            let (mut stream, _) = listener.accept().await.unwrap();
            let ping: RequestEnvelope = read_frame(&mut stream).await.unwrap();
            assert!(matches!(ping.action, DaemonAction::Ping));
            tokio::time::pause();
            tokio::time::sleep(START_NOTICE_DELAY + Duration::from_secs(1)).await;
            let announced_at = announced
                .get()
                .expect("startup notice while Ping is pending");
            assert!((START_NOTICE_DELAY..START_NOTICE_DELAY + RETRY_DELAY).contains(&announced_at));
            tokio::time::resume();
            answer(&mut stream, ping, Ok(DaemonReply::Pong)).await;
        };
        let (outcome, ()) = tokio::join!(readiness, peer);
        assert!(matches!(outcome, StartupOutcome::Ready(())));
    }

    #[test]
    fn terminal_notice_routes_follow_ownership_and_splash_lifetime() {
        let _lock = NOTICE_TEST_LOCK.blocking_lock();
        capture_notice_stderr();
        assert_eq!(startup_notice_interval(), Duration::from_secs(30));
        let owner = TerminalNoticeOwnership::claim();
        emit_terminal_notice("before splash".into());
        assert_eq!(startup_notice_interval(), Duration::from_secs(30));
        let (route, mut receiver) = StartupNoticeRoute::open();
        assert_eq!(startup_notice_interval(), Duration::from_secs(1));
        assert_eq!(receiver.try_recv().unwrap(), "before splash");
        drop(route);
        emit_terminal_notice("gap".into());
        let notices = mj_chat::chat::Notices::default();
        route_notices_to_dashboard(notices.clone());
        assert_eq!(notices.current().as_deref(), Some("gap"));
        assert_eq!(startup_notice_interval(), Duration::from_secs(30));
        emit_terminal_notice("dashboard".into());
        assert_eq!(notices.current().as_deref(), Some("dashboard"));
        drop(owner);
        emit_terminal_notice("after".into());
        assert_eq!(take_notice_stderr(), ["after"]);
    }

    #[test]
    fn closed_splash_receiver_never_writes_while_terminal_owned() {
        let _lock = NOTICE_TEST_LOCK.blocking_lock();
        capture_notice_stderr();
        let owner = TerminalNoticeOwnership::claim();
        let (route, receiver) = StartupNoticeRoute::open();
        drop(receiver);
        emit_terminal_notice("lost".into());
        assert!(take_notice_stderr().is_empty());
        drop(route);
        drop(owner);
    }

    #[test]
    fn old_splash_route_does_not_clear_new_dashboard_sink() {
        let _lock = NOTICE_TEST_LOCK.blocking_lock();
        let owner = TerminalNoticeOwnership::claim();
        let (route, _receiver) = StartupNoticeRoute::open();
        let notices = mj_chat::chat::Notices::default();
        route_notices_to_dashboard(notices.clone());
        drop(route);
        emit_terminal_notice("still routed".into());
        assert_eq!(notices.current().as_deref(), Some("still routed"));
        drop(owner);
    }

    // Hard-won: #1568: a slow blocker query held up startup lock retries.
    #[tokio::test(start_paused = true)]
    async fn startup_lock_retries_and_aborts_its_pending_blocker_query() {
        const CHILD: &str = "MJ_TEST_PENDING_STARTUP_BLOCKERS";
        const TEST: &str =
            "daemon::tests::startup_lock_retries_and_aborts_its_pending_blocker_query";
        if crate::test_support::rerun_in_isolated_child(CHILD, TEST) {
            return;
        }
        let _notice_lock = NOTICE_TEST_LOCK.lock().await;
        let path = DataLayout::current().daemon_start_lock();
        let held = acquire_start_guard(path.clone()).await.unwrap();
        let (listener, metadata) = fake_daemon(std::process::id()).await;
        fs::write(metadata_path(), serde_json::to_vec(&metadata).unwrap()).unwrap();
        let (route, mut notices) = StartupNoticeRoute::open();
        let waiting = mj_core::runtime::spawn(acquire_start_lock(path, false));
        let mut stream = tokio::time::timeout(START_NOTICE_DELAY + Duration::from_secs(1), async {
            let (mut stream, _) = listener.accept().await.unwrap();
            let request: RequestEnvelope = read_frame(&mut stream).await.unwrap();
            assert!(matches!(request.action, DaemonAction::UpgradeBlockers));
            stream
        })
        .await
        .unwrap();
        let notice = tokio::time::timeout(
            BLOCKER_PREWARM_LEAD + Duration::from_secs(1),
            notices.recv(),
        )
        .await
        .unwrap()
        .unwrap();
        assert!(notice.contains("another client"), "{notice}");
        drop(held);

        // The peer never replies. Acquiring the lock must end the wait and
        // close the blocker connection before the old two-second RPC cap.
        tokio::time::timeout(Duration::from_secs(1), async {
            waiting.await.unwrap().unwrap();
            use tokio::io::AsyncReadExt;
            assert_eq!(stream.read(&mut [0]).await.unwrap(), 0);
        })
        .await
        .unwrap();
        drop(route);
    }

    // Hard-won: #1568: a post-ack timeout sent the client back to PrepareUpgrade.
    #[tokio::test(start_paused = true)]
    async fn handoff_release_timeout_does_not_ask_for_admission_again() {
        const CHILD: &str = "MJ_TEST_HANDOFF_RELEASE_TIMEOUT";
        const TEST: &str =
            "daemon::tests::handoff_release_timeout_does_not_ask_for_admission_again";
        if crate::test_support::rerun_in_isolated_child(CHILD, TEST) {
            return;
        }
        let _held = ControllerStoreGuard::acquire().unwrap();
        let (listener, metadata) = fake_daemon(std::process::id()).await;
        fs::write(metadata_path(), serde_json::to_vec(&metadata).unwrap()).unwrap();
        let peer = mj_core::runtime::spawn(async move {
            let (mut stream, _) = listener.accept().await.unwrap();
            let request: RequestEnvelope = read_frame(&mut stream).await.unwrap();
            assert!(matches!(request.action, DaemonAction::PrepareUpgrade));
            // A partially written replacement record does not authorize
            // moving on while the daemon still holds the store.
            fs::write(metadata_path(), b"{").unwrap();
            tokio::time::sleep(Duration::from_secs(6)).await;
            answer(&mut stream, request, Ok(DaemonReply::Done)).await;
            listener
        });
        let error = tokio::time::timeout(
            STOP_TIMEOUT + Duration::from_secs(10),
            hand_off_daemon(&metadata),
        )
        .await
        .unwrap()
        .unwrap_err();
        assert!(format!("{error:#}").contains("accepted the handoff"));
        let listener = peer.await.unwrap();
        assert!(
            tokio::time::timeout(Duration::from_millis(100), listener.accept())
                .await
                .is_err()
        );
    }

    #[tokio::test(start_paused = true)]
    async fn handoff_waits_for_store_release_when_peer_drops_during_shutdown() {
        const CHILD: &str = "MJ_TEST_HANDOFF_PEER_DROP";
        const TEST: &str =
            "daemon::tests::handoff_waits_for_store_release_when_peer_drops_during_shutdown";
        if crate::test_support::rerun_in_isolated_child(CHILD, TEST) {
            return;
        }
        let held = ControllerStoreGuard::acquire().unwrap();
        let (listener, metadata) = fake_daemon(std::process::id()).await;
        fs::write(metadata_path(), serde_json::to_vec(&metadata).unwrap()).unwrap();
        let peer = mj_core::runtime::spawn(async move {
            let (mut stream, _) = listener.accept().await.unwrap();
            let request: RequestEnvelope = read_frame(&mut stream).await.unwrap();
            assert!(matches!(request.action, DaemonAction::PrepareUpgrade));
            // Drop socket and listener first, then release the store guard
            // shortly afterward, matching real teardown ordering.
            drop(stream);
            drop(listener);
            tokio::time::sleep(Duration::from_millis(300)).await;
            drop(held);
        });
        tokio::time::timeout(Duration::from_secs(5), hand_off_daemon(&metadata))
            .await
            .unwrap()
            .unwrap();
        peer.await.unwrap();
    }

    // Hard-won: #1568: a draining daemon left the keep-alive displaying Attached.
    #[tokio::test]
    async fn attachment_reports_upgrade_refusal_within_the_same_refresh() {
        const CHILD: &str = "MJ_TEST_ATTACHMENT_UPGRADE_REFUSAL";
        const TEST: &str =
            "daemon::tests::attachment_reports_upgrade_refusal_within_the_same_refresh";
        if crate::test_support::rerun_in_isolated_child(CHILD, TEST) {
            return;
        }
        let (listener, mut metadata) = fake_daemon(std::process::id()).await;
        let identity = test_daemon_identity(&metadata.build_version);
        metadata.instance_id.clone_from(&identity.instance_id);
        fs::write(metadata_path(), serde_json::to_vec(&metadata).unwrap()).unwrap();
        let api = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        mj_client::daemon::write_api_endpoint(&mj_client::daemon::ApiEndpointMetadata {
            address: api.local_addr().unwrap(),
            token: "attachment-test".into(),
            pid: metadata.pid,
            instance_id: metadata.instance_id.clone(),
            protocol_version: PROTOCOL_VERSION,
        })
        .unwrap();
        let refusing = std::sync::Arc::new(tokio::sync::Notify::new());
        let app = axum::Router::new().route(
            "/api/v1/terminal-clients/display-client/attach",
            axum::routing::post({
                let refusing = refusing.clone();
                move || async move {
                    refusing.notified().await;
                    (
                        axum::http::StatusCode::SERVICE_UNAVAILABLE,
                        axum::Json(serde_json::json!({
                            "error": "handoff in progress", "code": "daemon_handoff"
                        })),
                    )
                }
            }),
        );
        let api = mj_core::runtime::spawn(async move { axum::serve(api, app).await.unwrap() });
        let control = mj_core::runtime::spawn(async move {
            // One identity check for the running build and one for the HTTP endpoint.
            for _ in 0..2 {
                let (mut stream, _) = listener.accept().await.unwrap();
                let request: RequestEnvelope = read_frame(&mut stream).await.unwrap();
                assert!(matches!(request.action, DaemonAction::Identity));
                answer(
                    &mut stream,
                    request,
                    Ok(DaemonReply::Identity(identity.clone())),
                )
                .await;
            }
        });
        let cancellation = CancellationToken::new();
        let Attachment { task, mut presence } =
            maintain_attachment("display-client".into(), cancellation.clone());
        assert!(
            tokio::time::timeout(Duration::from_millis(2100), presence.changed())
                .await
                .is_err()
        );
        assert_eq!(*presence.borrow(), DaemonPresence::Attached);
        refusing.notify_one();
        tokio::time::timeout(Duration::from_secs(2), presence.changed())
            .await
            .unwrap()
            .unwrap();
        assert_eq!(
            *presence.borrow(),
            DaemonPresence::Missing("daemon upgrade handoff is in progress".into())
        );
        control.await.unwrap();
        api.abort();
        cancellation.cancel();
        task.await.unwrap();
    }

    // Hard-won: #1568: a pid-zero record with an unavailable Identity was treated as a host daemon.
    #[tokio::test]
    async fn pid_zero_is_container_placement_when_identity_fails() {
        let (listener, mut metadata) = fake_daemon(0).await;
        metadata.protocol_version -= 1;
        let peer = async {
            let (mut stream, _) = listener.accept().await.unwrap();
            let request: RequestEnvelope = read_frame(&mut stream).await.unwrap();
            assert!(matches!(request.action, DaemonAction::Identity));
            answer(&mut stream, request, Err("identity unavailable".into())).await;
        };
        let (identity, ()) = tokio::join!(daemon_identity_or_legacy(&metadata), peer);
        assert!(matches!(
            identity.placement,
            DaemonPlacement::Container { runtime: None, .. }
        ));
    }

    // Hard-won: #1568: startup ignored corruption even when the daemon owned the store.
    #[tokio::test]
    async fn a_corrupt_daemon_record_is_absent_only_with_a_free_host_store() {
        const CHILD: &str = "MJ_TEST_CORRUPT_DAEMON_RECORD";
        const TEST: &str =
            "daemon::tests::a_corrupt_daemon_record_is_absent_only_with_a_free_host_store";
        if crate::test_support::rerun_in_isolated_child(CHILD, TEST) {
            return;
        }
        fs::write(metadata_path(), b"{").unwrap();
        let held = ControllerStoreGuard::acquire().unwrap();
        let Err(error) = decide_existing_daemon().await else {
            panic!("startup accepted a corrupt daemon.json while the host store was held");
        };
        assert!(format!("{error:#}").contains("daemon.json"), "{error:#}");
        drop(held);
        assert!(matches!(
            decide_existing_daemon().await.unwrap(),
            ExistingDaemon::Absent
        ));
    }

    // Hard-won: #1566: startup guessed a legacy identity after abandoning a supported daemon's request.
    #[tokio::test]
    async fn startup_propagates_identity_failure_instead_of_guessing_placement() {
        const CHILD: &str = "MJ_TEST_STARTUP_IDENTITY_FAILURE";
        const TEST: &str =
            "daemon::tests::startup_propagates_identity_failure_instead_of_guessing_placement";
        if crate::test_support::rerun_in_isolated_child(CHILD, TEST) {
            return;
        }
        for build_version in [env!("CARGO_PKG_VERSION"), "0.0.1"] {
            let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
            let metadata = DaemonMetadata {
                protocol_version: PROTOCOL_VERSION,
                pid: std::process::id(),
                address: listener.local_addr().unwrap(),
                token: "isolated-identity-failure".into(),
                started_at: "test".into(),
                build_version: build_version.into(),
                instance_id: String::new(),
                placement: DaemonPlacement::Host,
            };
            fs::write(metadata_path(), serde_json::to_vec(&metadata).unwrap()).unwrap();
            let server = mj_core::runtime::spawn(async move {
                let (mut stream, _) = listener.accept().await.unwrap();
                let ping: RequestEnvelope = read_frame(&mut stream).await.unwrap();
                assert!(matches!(ping.action, DaemonAction::Ping));
                write_frame(
                    &mut stream,
                    &ResponseEnvelope {
                        protocol_version: ping.protocol_version,
                        request_id: ping.request_id,
                        result: Ok(DaemonReply::Pong),
                    },
                )
                .await
                .unwrap();
                let identity: RequestEnvelope = read_frame(&mut stream).await.unwrap();
                assert!(matches!(identity.action, DaemonAction::Identity));
                write_frame(
                    &mut stream,
                    &ResponseEnvelope {
                        protocol_version: identity.protocol_version,
                        request_id: identity.request_id,
                        result: Err("identity unavailable".into()),
                    },
                )
                .await
                .unwrap();
                use tokio::io::AsyncReadExt;
                let mut byte = [0];
                assert_eq!(stream.read(&mut byte).await.unwrap(), 0);
            });
            let error = match decide_existing_daemon().await {
                Err(error) => error,
                Ok(_) => panic!("startup used a daemon without its identity"),
            };
            let message = format!("{error:#}");
            assert!(message.contains("identity unavailable"), "{message}");
            server.await.unwrap();
        }
    }

    // Hard-won: #1566: guessed RPC deadlines blocked startup and same-protocol upgrades under load.
    #[tokio::test]
    async fn startup_waits_for_slow_identity_before_replacing_an_older_release() {
        const CHILD: &str = "MJ_TEST_SLOW_STARTUP_IDENTITY";
        const TEST: &str =
            "daemon::tests::startup_waits_for_slow_identity_before_replacing_an_older_release";
        if crate::test_support::rerun_in_isolated_child(CHILD, TEST) {
            return;
        }
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let metadata = DaemonMetadata {
            protocol_version: PROTOCOL_VERSION,
            pid: std::process::id(),
            address: listener.local_addr().unwrap(),
            token: "isolated-slow-identity".into(),
            started_at: "test".into(),
            build_version: "0.0.1".into(),
            instance_id: String::new(),
            placement: DaemonPlacement::Host,
        };
        fs::write(metadata_path(), serde_json::to_vec(&metadata).unwrap()).unwrap();
        let (received, mut waiting) = tokio::sync::mpsc::unbounded_channel();
        let server = mj_core::runtime::spawn(async move {
            let (mut stream, _) = listener.accept().await.unwrap();
            for is_identity in [false, true] {
                let request: RequestEnvelope = read_frame(&mut stream).await.unwrap();
                assert!(if is_identity {
                    matches!(request.action, DaemonAction::Identity)
                } else {
                    matches!(request.action, DaemonAction::Ping)
                });
                if is_identity {
                    let (release, released) = tokio::sync::oneshot::channel();
                    received.send(release).unwrap();
                    released.await.unwrap();
                }
                let reply = if is_identity {
                    DaemonReply::Identity(DaemonIdentity {
                        instance_id: "isolated-slow-identity".into(),
                        build_version: "0.0.1".into(),
                        // Avoid a host store check: this peer represents a
                        // container daemon with its own volume and store.
                        placement: DaemonPlacement::Container {
                            name: "isolated-slow-identity".into(),
                            runtime: None,
                        },
                    })
                } else {
                    DaemonReply::Pong
                };
                write_frame(
                    &mut stream,
                    &ResponseEnvelope {
                        protocol_version: request.protocol_version,
                        request_id: request.request_id,
                        result: Ok(reply),
                    },
                )
                .await
                .unwrap();
            }
        });
        let decision = decide_existing_daemon();
        tokio::pin!(decision);
        let release = tokio::select! {
            result = &mut decision => panic!("startup finished before Identity replied: {}", result.is_ok()),
            release = waiting.recv() => release.unwrap(),
        };
        tokio::time::pause();
        tokio::time::advance(Duration::from_secs(3)).await;
        // Poll after the old deadline, before releasing Identity's reply.
        assert!(
            std::future::poll_fn(|cx| {
                std::task::Poll::Ready(decision.as_mut().poll(cx).is_pending())
            })
            .await,
            "startup abandoned its pending Identity request"
        );
        release.send(()).unwrap();
        assert!(matches!(
            decision.await.unwrap(),
            ExistingDaemon::Replace { .. }
        ));
        server.await.unwrap();
    }

    // Hard-won: 413864386: the startup splash displayed frozen blocker ages for thirty seconds.
    #[tokio::test]
    async fn splash_refreshes_blockers_each_second_for_replacing_and_queued_clients() {
        const CHILD: &str = "MJ_TEST_LIVE_HANDOFF_NOTICES";
        const TEST: &str =
            "daemon::tests::splash_refreshes_blockers_each_second_for_replacing_and_queued_clients";
        if crate::test_support::rerun_in_isolated_child(CHILD, TEST) {
            return;
        }
        let _notice_lock = NOTICE_TEST_LOCK.lock().await;
        // A live daemon owns the store; the handoff treats a free store as a
        // daemon that has gone.
        let _store = ControllerStoreGuard::acquire().unwrap();
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let metadata = DaemonMetadata {
            protocol_version: PROTOCOL_VERSION,
            pid: std::process::id(),
            address: listener.local_addr().unwrap(),
            token: "isolated-notices".into(),
            started_at: "test".into(),
            build_version: env!("CARGO_PKG_VERSION").into(),
            instance_id: String::new(),
            placement: DaemonPlacement::Host,
        };
        fs::write(metadata_path(), serde_json::to_vec(&metadata).unwrap()).unwrap();
        let server = mj_core::runtime::spawn(async move {
            use std::io::{Error, ErrorKind};

            // Cancelling a waiter can close either its admission exchange or
            // its background blocker query while the fake daemon is replying.
            let disconnected = |error: &anyhow::Error| {
                error.downcast_ref::<Error>().is_some_and(|error| {
                    matches!(
                        error.kind(),
                        ErrorKind::UnexpectedEof
                            | ErrorKind::BrokenPipe
                            | ErrorKind::ConnectionReset
                    )
                })
            };
            let mut age = 0;
            loop {
                let (mut stream, _) = listener.accept().await.unwrap();
                let request: RequestEnvelope = match read_frame(&mut stream).await {
                    Ok(request) => request,
                    Err(error) if disconnected(&error) => continue,
                    Err(error) => panic!("read fake daemon request: {error:#}"),
                };
                let reply = match request.action {
                    DaemonAction::Identity => DaemonReply::Identity(DaemonIdentity {
                        instance_id: "isolated-notices".into(),
                        build_version: env!("CARGO_PKG_VERSION").into(),
                        placement: DaemonPlacement::Host,
                    }),
                    DaemonAction::PrepareUpgrade => DaemonReply::UpgradePending,
                    DaemonAction::UpgradeBlockers => {
                        age += 1;
                        DaemonReply::UpgradeBlockers(vec![format!("session lifecycle ({age}s)")])
                    }
                    action => panic!("unexpected management action {action:?}"),
                };
                if let Err(error) = write_frame(
                    &mut stream,
                    &ResponseEnvelope {
                        protocol_version: request.protocol_version,
                        request_id: request.request_id,
                        result: Ok(reply),
                    },
                )
                .await
                {
                    assert!(disconnected(&error), "write fake daemon reply: {error:#}");
                }
            }
        });
        let (_route, mut notices) = StartupNoticeRoute::open();
        let path = DataLayout::current().daemon_start_lock();
        let held = acquire_start_guard(path.clone()).await.unwrap();
        for queued in [false, true] {
            let metadata = metadata.clone();
            let path = path.clone();
            let waiting = mj_core::runtime::spawn(async move {
                if queued {
                    let _guard = acquire_shared_start_guard(path).await?;
                    Ok(())
                } else {
                    hand_off_daemon(&metadata).await
                }
            });
            let first = tokio::time::timeout(Duration::from_secs(15), notices.recv())
                .await
                .unwrap()
                .unwrap();
            let second = tokio::time::timeout(Duration::from_secs(3), notices.recv())
                .await
                .expect("the splash age must refresh without waiting thirty seconds")
                .unwrap();
            assert!(first.contains("session lifecycle ("), "{first}");
            assert!(second.contains("session lifecycle ("), "{second}");
            assert_ne!(first, second, "a fresh daemon age must reach the splash");
            if queued {
                assert!(first.contains("another client"), "{first}");
            }
            waiting.abort();
            assert!(waiting.await.unwrap_err().is_cancelled());
        }
        drop(held);
        server.abort();
        assert!(server.await.unwrap_err().is_cancelled());
    }

    async fn viewer_fixture(
        statuses: Vec<mj_client::web::WebViewerAccess>,
    ) -> (
        mj_client::http::HttpDaemonClient,
        tokio::task::JoinHandle<()>,
    ) {
        use axum::{Json, Router, routing::get};
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let client = mj_client::http::HttpDaemonClient::new(
            format!("http://{}", listener.local_addr().unwrap()),
            "test",
        )
        .unwrap();
        let statuses = std::sync::Arc::new(std::sync::Mutex::new(statuses.into_iter()));
        let router = Router::new().route(
            "/api/v1/terminal/web-viewer/access",
            get(move || {
                let access = statuses.lock().unwrap().next();
                async move {
                    match access {
                        Some(access) => Json(access),
                        None => std::future::pending().await,
                    }
                }
            }),
        );
        let task = mj_core::runtime::spawn(async move {
            axum::serve(listener, router).await.unwrap();
        });
        (client, task)
    }

    #[tokio::test]
    async fn api_waits_for_the_viewer_without_a_retry_command() {
        let (client, task) = viewer_fixture(vec![
            mj_client::web::WebViewerAccess::Starting,
            mj_client::web::WebViewerAccess::Starting,
            mj_client::web::WebViewerAccess::Ready {
                viewer_url: "http://127.0.0.1:1234".into(),
                viewer_code: "test".into(),
                qr_login_url: None,
                fallback_reason: None,
                local_address: Some("127.0.0.1:1234".parse().unwrap()),
                certificate_sha256: None,
            },
        ])
        .await;
        assert!(matches!(
            wait_for_web_access(&client).await.unwrap(),
            mj_client::web::WebViewerAccess::Ready { viewer_url, .. }
                if viewer_url == "http://127.0.0.1:1234"
        ));
        task.abort();
        assert!(task.await.unwrap_err().is_cancelled());
    }

    #[tokio::test]
    async fn viewer_startup_reports_failure_and_bounds_a_stalled_start() {
        let (client, task) = viewer_fixture(vec![
            mj_client::web::WebViewerAccess::Starting,
            mj_client::web::WebViewerAccess::Failed {
                address: "127.0.0.1:1234".parse().unwrap(),
                message: "port unavailable".into(),
                port_conflict: false,
            },
        ])
        .await;
        assert!(
            wait_for_web_access(&client)
                .await
                .unwrap_err()
                .to_string()
                .contains("port unavailable")
        );
        task.abort();
        assert!(task.await.unwrap_err().is_cancelled());
        let (client, task) = viewer_fixture(vec![]).await;
        let start = tokio::time::Instant::now();
        let timeout = Duration::from_millis(100);
        assert!(
            wait_for_web_access_with_timeout(&client, timeout)
                .await
                .unwrap_err()
                .to_string()
                .contains("timed out")
        );
        assert!(start.elapsed() >= timeout);
        task.abort();
        assert!(task.await.unwrap_err().is_cancelled());
    }
    // Hard-won: 2.75.0: failed login discovery stopped a healthy daemon.
    #[tokio::test]
    async fn failed_host_login_preparation_never_requests_handoff() {
        if crate::test_support::rerun_in_isolated_child(
            "MJ_TEST_HOST_LOGIN_PREFLIGHT_FAILURE",
            "daemon::tests::failed_host_login_preparation_never_requests_handoff",
        ) {
            return;
        }
        let (listener, metadata) = fake_daemon(std::process::id()).await;
        let startup = acquire_start_guard(DataLayout::current().daemon_start_lock())
            .await
            .unwrap();
        let mut prepared = PreparedDaemonLaunch::default();
        let error = replace_daemon_with_resolver(
            &StartLockHeld::from(&startup),
            &metadata,
            &DaemonPlacement::Host,
            &mut prepared,
            || anyhow::bail!("simulated login discovery failure"),
        )
        .await
        .unwrap_err();
        assert!(format!("{error:#}").contains("simulated login discovery failure"));
        assert!(
            tokio::time::timeout(Duration::from_millis(100), listener.accept())
                .await
                .is_err()
        );
    }

    // Hard-won: 2.75.0: discovery ran only after handoff and could fail there.
    #[tokio::test]
    async fn host_launch_reuses_prepared_login_environment() {
        if crate::test_support::rerun_in_isolated_child(
            "MJ_TEST_HOST_LOGIN_PREFLIGHT_REUSE",
            "daemon::tests::host_launch_reuses_prepared_login_environment",
        ) {
            return;
        }
        let mut prepared = PreparedDaemonLaunch::default();
        prepared
            .resolve(|| {
                let mut environment = mj_harness_install::login_environment::Environment::new();
                environment.insert("MJ_TEST_PREPARED_LOGIN".into(), "restored".into());
                Ok(Some(environment))
            })
            .await
            .unwrap();
        prepared
            .resolve(|| panic!("login environment discovered twice"))
            .await
            .unwrap();
        let command = host_daemon_command(prepared.login_environment.unwrap()).unwrap();
        assert!(command.get_envs().any(|(key, value)| {
            key == "MJ_TEST_PREPARED_LOGIN" && value == Some(std::ffi::OsStr::new("restored"))
        }));
    }

    #[test]
    fn session_indicators_accept_each_marker_and_worker_ancestor() {
        assert!(session_indicators(true, false, || panic!(
            "marker suffices"
        )));
        assert!(session_indicators(false, true, || panic!(
            "marker suffices"
        )));
        assert!(session_indicators(false, false, || true));
        assert!(!session_indicators(false, false, || false));
    }

    #[cfg(target_os = "linux")]
    #[test]
    fn scope_selection_checks_manager_program_and_linger() {
        use std::os::unix::fs::PermissionsExt;
        let dir = tempfile::tempdir().unwrap();
        let runtime = dir.path().join("runtime");
        let programs = dir.path().join("bin");
        let linger = dir.path().join("linger");
        fs::create_dir_all(runtime.join("systemd")).unwrap();
        fs::create_dir_all(&programs).unwrap();
        fs::create_dir_all(&linger).unwrap();
        let mut env = mj_harness_install::login_environment::Environment::new();
        env.insert("PATH".into(), programs.to_string_lossy().into_owned());
        env.insert(
            "XDG_RUNTIME_DIR".into(),
            runtime.to_string_lossy().into_owned(),
        );
        let choose = || daemon_scope_launcher_at(Some(&env), 42, "tester", &linger);
        assert!(choose().is_none(), "missing manager socket");
        fs::write(runtime.join("systemd/private"), "").unwrap();
        assert!(choose().is_none(), "missing systemd-run");
        let program = programs.join("systemd-run");
        fs::write(&program, "#!/bin/sh\n").unwrap();
        fs::set_permissions(&program, fs::Permissions::from_mode(0o755)).unwrap();
        assert!(choose().is_none(), "missing linger");
        fs::write(linger.join("tester"), "").unwrap();
        assert_eq!(choose(), Some((program, runtime)));
    }

    #[cfg(target_os = "linux")]
    #[tokio::test]
    async fn rejected_service_with_failed_fallback_reports_exit_promptly() {
        let launched = LaunchedDaemon {
            pid: 0,
            log_offset: 0,
            container: None,
            service_unit: None,

            service_pid_unknown: false,

            started_at: None,

            prior_daemon_logs: HashSet::new(),
            launch_id: None,
        };
        let result: StartupOutcome<()> = tokio::time::timeout(
            Duration::from_secs(2),
            wait_for_ready_daemon(
                || async { launched.is_alive().await },
                || async { Err(anyhow!("not ready")) },
                |_| {},
            ),
        )
        .await
        .expect("a rejected service must not wait for the readiness deadline");
        assert!(matches!(result, StartupOutcome::Exited));
    }

    #[test]
    fn host_daemon_command_removes_session_environment_even_from_login() {
        let mut environment = mj_harness_install::login_environment::Environment::new();
        for name in [
            "MJ_SESSION_ID",
            "MJ_SESSION_BASH_ENV",
            mj_core::worker_launch::SESSION_NITRO_MBX_ENV,
            mj_core::worker_launch::SESSION_GIT_CONFIG_INCLUDE_PATH,
            mj_core::worker_launch::SESSION_MANAGED_SUBAGENT_ENV,
            mj_core::worker_launch::SESSION_RAW_LAUNCH_RECORD_ENV,
            mj_core::worker_launch::SESSION_MESSAGE_MCP_ENV,
            mj_core::worker_launch::SESSION_PROJECT_TOOLS_ROOTS,
        ] {
            environment.insert(name.into(), "session".into());
        }
        let command = host_daemon_command(Some(environment)).unwrap();
        for (name, value) in command.get_envs() {
            if name.to_string_lossy().starts_with("MJ_SESSION_") {
                assert!(value.is_none(), "session variable {name:?} survived");
            }
        }
    }

    #[cfg(target_os = "linux")]
    #[test]
    fn waiter_service_keeps_values_out_of_arguments_and_uses_client_inode() {
        use std::os::unix::fs::PermissionsExt;
        let directory = tempfile::tempdir().unwrap();
        let capture = directory.path().join("args");
        let systemd_run = directory.path().join("systemd-run");
        let systemctl = directory.path().join("systemctl");
        fs::write(
            &systemd_run,
            "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$MJ_TEST_CAPTURE\"\n",
        )
        .unwrap();
        fs::write(&systemctl, "#!/bin/sh\nprintf '123\\n'\n").unwrap();
        for path in [&systemd_run, &systemctl] {
            fs::set_permissions(path, fs::Permissions::from_mode(0o755)).unwrap();
        }
        let mut environment = mj_harness_install::login_environment::Environment::new();
        environment.insert(
            "PATH".into(),
            directory.path().to_string_lossy().into_owned(),
        );
        environment.insert("XDG_RUNTIME_DIR".into(), "login-runtime-conflict".into());
        environment.insert(
            "DBUS_SESSION_BUS_ADDRESS".into(),
            "login-bus-conflict".into(),
        );
        environment.insert(
            "MJ_TEST_CAPTURE".into(),
            capture.to_string_lossy().into_owned(),
        );
        environment.insert("MJ_TEST_SECRET".into(), "secret value".into());
        let waiter = host_daemon_command_with_scope(
            Some(environment.clone()),
            Some((systemd_run.clone(), directory.path().to_path_buf())),
            SystemdOomSupport {
                scope: true,
                service: true,
            },
            None,
        )
        .unwrap();
        assert!(waiter.get_args().any(|arg| arg == "--scope"));
        assert!(
            waiter
                .get_args()
                .collect::<Vec<_>>()
                .windows(2)
                .any(|args| args == ["-p", "OOMPolicy=continue"])
        );
        let selected_bus = format!("unix:path={}/bus", directory.path().display());
        for (name, expected) in [
            ("XDG_RUNTIME_DIR", directory.path().as_os_str()),
            (
                "DBUS_SESSION_BUS_ADDRESS",
                std::ffi::OsStr::new(&selected_bus),
            ),
        ] {
            assert!(
                waiter
                    .get_envs()
                    .any(|(key, value)| key == name && value == Some(expected))
            );
        }
        // The waiter can carry stale values; systemd must still receive the
        // runtime and bus selected for this launch.
        let mut waiter = waiter;
        waiter
            .env("XDG_RUNTIME_DIR", "waiter-runtime-conflict")
            .env("DBUS_SESSION_BUS_ADDRESS", "waiter-bus-conflict");
        let log = directory.path().join("daemon.log");
        let result = launch_waiter_service(
            &waiter,
            Some(&environment),
            &systemd_run,
            directory.path(),
            &log,
            true,
            None,
        )
        .unwrap();
        let WaiterServiceOutcome::Accepted {
            pid,
            environment: control_environment,
            ..
        } = result
        else {
            panic!("expected an accepted service")
        };
        assert_eq!(pid, Some(123));
        assert_eq!(
            control_environment.get(std::ffi::OsStr::new("XDG_RUNTIME_DIR")),
            Some(&directory.path().as_os_str().to_owned())
        );
        assert_eq!(
            control_environment.get(std::ffi::OsStr::new("DBUS_SESSION_BUS_ADDRESS")),
            Some(&std::ffi::OsString::from(&selected_bus))
        );
        assert!(!control_environment.contains_key(std::ffi::OsStr::new("MJ_TEST_SECRET")));
        let args = fs::read_to_string(&capture).unwrap();
        assert!(args.lines().any(|arg| arg == "--setenv=MJ_TEST_SECRET"));
        assert_eq!(
            args.lines()
                .filter(|arg| *arg == "--clean-environment")
                .count(),
            1
        );
        assert!(args.lines().any(|arg| arg == "--keep-env=MJ_TEST_SECRET"));
        assert!(!args.contains("secret value"));
        assert!(args.lines().any(|arg| arg == "Type=exec"));
        assert!(
            args.lines()
                .take_while(|arg| *arg != "--")
                .collect::<Vec<_>>()
                .windows(2)
                .any(|args| args == ["-p", "OOMPolicy=continue"])
        );
        assert!(
            args.lines()
                .any(|arg| arg == format!("/proc/{}/exe", std::process::id()))
        );
        assert!(args.lines().any(|arg| arg
            == format!(
                "--working-directory={}",
                waiter.get_current_dir().unwrap().display()
            )));
        assert!(
            args.lines()
                .any(|arg| arg == format!("StandardOutput=append:{}", log.display()))
        );
        assert!(
            args.lines()
                .any(|arg| arg == format!("StandardError=append:{}", log.display()))
        );
        for name in ["MJ_CONFIG_DIR", "MJ_DATA_DIR"] {
            assert!(args.lines().any(|arg| arg == format!("--setenv={name}")));
        }
        fs::write(&systemctl, "#!/bin/sh\nprintf '0\\n'\n").unwrap();
        let WaiterServiceOutcome::Accepted { pid, .. } = launch_waiter_service(
            &waiter,
            Some(&environment),
            &systemd_run,
            directory.path(),
            &log,
            false,
            None,
        )
        .unwrap() else {
            panic!("expected an accepted service")
        };
        assert_eq!(pid, Some(0), "an exited service reports MainPID zero");
        let args = fs::read_to_string(&capture).unwrap();
        assert!(
            !args
                .lines()
                .take_while(|arg| *arg != "--")
                .any(|arg| arg == "OOMPolicy=continue")
        );
        assert!(!process_is_alive(pid.unwrap()));
    }

    // Hard-won: #1718: an ambiguous service start raced an adopted fallback.
    #[cfg(target_os = "linux")]
    #[test]
    fn ambiguous_systemd_start_only_falls_back_for_inactive_or_missing_unit() {
        use std::os::unix::fs::PermissionsExt;
        let dir = tempfile::tempdir().unwrap();
        let run = dir.path().join("systemd-run");
        let ctl = dir.path().join("systemctl");
        let state = dir.path().join("state");
        fs::write(&run, "#!/bin/sh\nexit 1\n").unwrap();
        fs::write(&ctl, "#!/bin/sh\n/bin/cat \"$MJ_TEST_UNIT_STATE\"\n").unwrap();
        for path in [&run, &ctl] {
            fs::set_permissions(path, fs::Permissions::from_mode(0o755)).unwrap();
        }
        let mut env = mj_harness_install::login_environment::Environment::new();
        env.insert("PATH".into(), dir.path().to_string_lossy().into_owned());
        env.insert(
            "MJ_TEST_UNIT_STATE".into(),
            state.to_string_lossy().into_owned(),
        );
        let waiter = host_daemon_command_with_scope(
            Some(env.clone()),
            Some((run.clone(), dir.path().into())),
            SystemdOomSupport::default(),
            None,
        )
        .unwrap();
        assert!(!waiter.get_args().any(|arg| arg == "OOMPolicy=continue"));
        for (reply, accepted) in [
            ("LoadState=loaded\nActiveState=active\nJob=\n", true),
            ("LoadState=loaded\nActiveState=activating\nJob=\n", true),
            ("LoadState=loaded\nActiveState=reloading\nJob=\n", true),
            (
                "LoadState=loaded\nActiveState=inactive\nJob=7 /job/7\n",
                true,
            ),
            ("LoadState=loaded\nActiveState=inactive\nJob=\n", false),
            ("LoadState=loaded\nActiveState=failed\nJob=\n", false),
            ("LoadState=not-found\nActiveState=inactive\nJob=\n", false),
            ("unparseable\n", true),
        ] {
            fs::write(&state, reply).unwrap();
            let result = launch_waiter_service(
                &waiter,
                Some(&env),
                &run,
                dir.path(),
                &dir.path().join("log"),
                false,
                None,
            )
            .unwrap();
            assert_eq!(
                matches!(result, WaiterServiceOutcome::Unknown { .. }),
                accepted,
                "{reply}: {result:?}"
            );
            if !accepted {
                assert!(matches!(result, WaiterServiceOutcome::Rejected { .. }));
            }
        }
        fs::write(
            &ctl,
            "#!/bin/sh\ncase \"$*\" in *show-environment*) exit 0;; *) exit 1;; esac\n",
        )
        .unwrap();
        assert!(
            matches!(
                launch_waiter_service(
                    &waiter,
                    Some(&env),
                    &run,
                    dir.path(),
                    &dir.path().join("log"),
                    false,
                    None,
                )
                .unwrap(),
                WaiterServiceOutcome::Unknown { .. }
            ),
            "query failure with reachable manager stays ambiguous"
        );
        fs::write(&ctl, "#!/bin/sh\ncase \"$*\" in *show-environment*) exit 0;; *) echo 'Failed to connect to user scope bus via local transport: No such file or directory' >&2; exit 1;; esac\n").unwrap();
        assert!(
            matches!(
                launch_waiter_service(
                    &waiter,
                    Some(&env),
                    &run,
                    dir.path(),
                    &dir.path().join("log"),
                    false,
                    None,
                )
                .unwrap(),
                WaiterServiceOutcome::Unknown { .. }
            ),
            "connection failure must fall back even if the bus recovers"
        );
        fs::write(&ctl, "#!/bin/sh\nexit 1\n").unwrap();
        assert!(
            matches!(
                launch_waiter_service(
                    &waiter,
                    Some(&env),
                    &run,
                    dir.path(),
                    &dir.path().join("log"),
                    false,
                    None,
                )
                .unwrap(),
                WaiterServiceOutcome::Unknown { .. }
            ),
            "unreachable manager must fall back"
        );
        fs::remove_file(&ctl).unwrap();
        assert!(
            matches!(
                launch_waiter_service(
                    &waiter,
                    Some(&env),
                    &run,
                    dir.path(),
                    &dir.path().join("log"),
                    false,
                    None,
                )
                .unwrap(),
                WaiterServiceOutcome::Unknown { .. }
            ),
            "query spawn failure must stay accepted"
        );
    }

    #[cfg(target_os = "linux")]
    #[test]
    fn failed_service_falls_back_only_if_waiter_launch_is_unclaimed() {
        use std::os::unix::fs::PermissionsExt;
        const CHILD: &str = "MJ_TEST_SERVICE_LAUNCH_CLAIM";
        const TEST: &str =
            "daemon::tests::failed_service_falls_back_only_if_waiter_launch_is_unclaimed";
        if crate::test_support::rerun_in_isolated_child(CHILD, TEST) {
            return;
        }
        let dir = tempfile::tempdir().unwrap();
        let run = dir.path().join("systemd-run");
        let ctl = dir.path().join("systemctl");
        let state = dir.path().join("state");
        let lock = dir.path().join("waiter.lock");
        fs::write(&run, "#!/bin/sh\nexit 1\n").unwrap();
        fs::write(&ctl, "#!/bin/sh\n/bin/cat \"$MJ_TEST_UNIT_STATE\"\n").unwrap();
        for path in [&run, &ctl] {
            fs::set_permissions(path, fs::Permissions::from_mode(0o755)).unwrap();
        }
        let mut environment = mj_harness_install::login_environment::Environment::new();
        environment.insert("PATH".into(), dir.path().to_string_lossy().into_owned());
        environment.insert(
            "MJ_TEST_UNIT_STATE".into(),
            state.to_string_lossy().into_owned(),
        );
        let mut waiter = std::process::Command::new("/bin/true");
        waiter.current_dir(dir.path());
        let launch = || {
            launch_waiter_service_with_timeouts(
                &waiter,
                Some(&environment),
                &run,
                dir.path(),
                &dir.path().join("log"),
                WaiterServiceSettings {
                    oom_policy: false,
                    timeouts: (Duration::from_secs(2), Duration::from_secs(2)),
                },
                Some(&lock),
            )
            .unwrap()
        };
        for reply in [
            "LoadState=loaded\nActiveState=inactive\nJob=\n",
            "LoadState=not-found\nActiveState=inactive\nJob=\n",
        ] {
            fs::write(&state, reply).unwrap();
            fs::write(&lock, "").unwrap();
            assert!(matches!(launch(), WaiterServiceOutcome::Rejected { .. }));
            let held = mj_core::file_lock::FileLock::acquire_blocking(&lock).unwrap();
            assert!(matches!(launch(), WaiterServiceOutcome::Unknown { .. }));
            drop(held);
            fs::write(&lock, "123\n").unwrap();
            assert!(matches!(launch(), WaiterServiceOutcome::Unknown { .. }));
            fs::remove_file(&lock).unwrap();
            assert!(matches!(launch(), WaiterServiceOutcome::Unknown { .. }));
        }
    }

    #[cfg(target_os = "linux")]
    #[test]
    fn oom_policy_support_requires_both_client_and_manager_versions() {
        use std::os::unix::fs::PermissionsExt;
        const CHILD: &str = "MJ_TEST_SYSTEMD_OOM_VERSIONS";
        const TEST: &str =
            "daemon::tests::oom_policy_support_requires_both_client_and_manager_versions";
        if crate::test_support::rerun_in_isolated_child(CHILD, TEST) {
            return;
        }
        let dir = tempfile::tempdir().unwrap();
        let ctl = dir.path().join("systemctl");
        let run = dir.path().join("systemd-run");
        fs::write(
            &ctl,
            "#!/bin/sh\nprintf '%s\\n' \"$MJ_TEST_MANAGER_VERSION\"\n",
        )
        .unwrap();
        fs::write(
            &run,
            "#!/bin/sh\nprintf '%s\\n' \"$MJ_TEST_CLIENT_VERSION\"\n",
        )
        .unwrap();
        for file in [&ctl, &run] {
            fs::set_permissions(file, fs::Permissions::from_mode(0o755)).unwrap();
        }
        let mut env = ServiceEnvironment::new();
        env.insert("PATH".into(), dir.path().as_os_str().to_owned());
        for (manager, client, service, scope) in [
            ("239", "systemd 253", false, false),
            ("243", "systemd 253", true, false),
            ("252", "systemd 253", true, false),
            (
                "253 (distribution)",
                "systemd 253 (distribution)",
                true,
                true,
            ),
            ("253", "systemd 252", true, false),
            ("253", "systemd 242", false, false),
            ("invalid", "systemd 253", false, false),
            ("253", "invalid", false, false),
        ] {
            env.insert("MJ_TEST_MANAGER_VERSION".into(), manager.into());
            env.insert("MJ_TEST_CLIENT_VERSION".into(), client.into());
            assert_eq!(
                systemd_oom_support(&run, &env),
                SystemdOomSupport { service, scope },
                "manager={manager:?}, client={client:?}"
            );
        }
        fs::remove_file(&run).unwrap();
        assert_eq!(
            systemd_oom_support(&run, &env),
            SystemdOomSupport::default()
        );
    }

    #[cfg(target_os = "linux")]
    #[test]
    fn rejected_service_fallback_rechecks_user_manager() {
        use std::os::unix::fs::PermissionsExt;
        const CHILD: &str = "MJ_TEST_FALLBACK_REPROBES_MANAGER";
        const TEST: &str = "daemon::tests::rejected_service_fallback_rechecks_user_manager";
        if crate::test_support::rerun_in_isolated_child(CHILD, TEST) {
            return;
        }
        let dir = tempfile::tempdir().unwrap();
        let ctl = dir.path().join("systemctl");
        let run = dir.path().join("systemd-run");
        let live = dir.path().join("live");
        fs::write(&ctl, "#!/bin/sh\nif [ \"$2\" = show-environment ]; then test -f \"$MJ_TEST_MANAGER\"; else echo 255; fi\n").unwrap();
        fs::write(&run, "#!/bin/sh\necho 'systemd 255'\n").unwrap();
        for path in [&ctl, &run] {
            fs::set_permissions(path, fs::Permissions::from_mode(0o755)).unwrap();
        }
        let mut environment = mj_harness_install::login_environment::Environment::new();
        environment.insert("PATH".into(), dir.path().to_string_lossy().into_owned());
        environment.insert(
            "MJ_TEST_MANAGER".into(),
            live.to_string_lossy().into_owned(),
        );
        environment.insert("MJ_DAEMON_TOKEN".into(), "discard me".into());
        let scope = Some((run.clone(), dir.path().to_path_buf()));
        let id = "a".repeat(64);
        fs::write(&live, "").unwrap();
        assert!(scope_with_live_manager(Some(&environment), scope.clone()).is_some());
        fs::remove_file(&live).unwrap();
        let direct =
            build_detached_fallback_command(Some(environment.clone()), scope.clone(), &id).unwrap();
        let args: Vec<_> = direct.get_args().collect();
        assert!(!args.iter().any(|arg| *arg == "--scope"));
        assert!(
            args.windows(2)
                .any(|pair| pair[0] == "--launch-id" && pair[1] == id.as_str())
        );
        assert!(args.last().is_some_and(|arg| *arg == "daemon-run"));
        assert!(
            !direct
                .get_envs()
                .any(|(name, value)| name == "MJ_DAEMON_TOKEN" && value.is_some())
        );

        fs::write(&live, "").unwrap();
        let scoped = build_detached_fallback_command(Some(environment), scope, &id).unwrap();
        let args: Vec<_> = scoped.get_args().collect();
        assert!(args.iter().any(|arg| *arg == "--scope"));
        assert!(args.iter().any(|arg| *arg == run.as_os_str()));
        assert!(
            args.windows(2)
                .any(|pair| pair[0] == "--launch-id" && pair[1] == id.as_str())
        );
        assert!(
            !scoped
                .get_envs()
                .any(|(name, value)| name == "MJ_DAEMON_TOKEN" && value.is_some())
        );
    }

    // Hard-won: #1718: a stale user-manager socket stalled launch indefinitely.
    #[cfg(target_os = "linux")]
    #[test]
    fn manager_probe_detects_disconnection_and_bounds_wait() {
        use std::os::unix::fs::PermissionsExt;
        let dir = tempfile::tempdir().unwrap();
        let ctl = dir.path().join("systemctl");
        let mut env = ServiceEnvironment::new();
        env.insert("PATH".into(), dir.path().as_os_str().to_owned());
        fs::write(&ctl, "#!/bin/sh\nexit 1\n").unwrap();
        fs::set_permissions(&ctl, fs::Permissions::from_mode(0o755)).unwrap();
        let mut login = mj_harness_install::login_environment::Environment::new();
        login.insert("PATH".into(), dir.path().to_string_lossy().into_owned());
        let scope = Some((dir.path().join("systemd-run"), dir.path().to_path_buf()));
        assert!(probe_user_manager(&env).is_err());
        assert!(scope_with_live_manager(Some(&login), scope.clone()).is_none());
        fs::write(&ctl, "#!/bin/sh\nexec /bin/sleep 30\n").unwrap();
        let started = Instant::now();
        assert!(probe_user_manager(&env).unwrap_err().contains("timed out"));
        assert!(started.elapsed() < Duration::from_secs(5));
        fs::write(&ctl, "#!/bin/sh\nexit 0\n").unwrap();
        assert!(probe_user_manager(&env).is_ok());
        assert_eq!(scope_with_live_manager(Some(&login), scope.clone()), scope);
    }

    // A stalled systemd client must not hold launch past its deadline, and its
    // process group must not survive it. Both pipes carry more than a pipe
    // buffer so a serialized drain would deadlock.
    #[cfg(target_os = "linux")]
    #[test]
    fn bounded_command_drains_pipes_and_kills_a_stalled_client() {
        let dir = tempfile::tempdir().unwrap();
        let pid_file = dir.path().join("pid");
        let mut command = std::process::Command::new("/bin/sh");
        command.arg("-c").arg(format!(
            "printf '%s' \"$$\" > \"{}\"\n\
                 head -c 131072 /dev/zero\n\
                 head -c 131072 /dev/zero >&2\n\
                 exec /bin/sleep 30\n",
            pid_file.display()
        ));
        let started = Instant::now();
        let output = run_bounded(&mut command, Duration::from_secs(2)).unwrap();
        assert!(started.elapsed() < Duration::from_secs(5));
        assert!(output.status.is_none(), "the stalled client was not killed");
        assert_eq!(output.stdout.len(), 131072);
        assert_eq!(output.stderr.len(), 131072);
        let pid: u32 = fs::read_to_string(pid_file)
            .unwrap()
            .trim()
            .parse()
            .unwrap();
        assert!(!process_is_alive(pid), "stalled systemd client survived");
    }

    // A timed-out systemd acknowledgement remains ambiguous even if the unit
    // is not yet visible to a query.
    #[cfg(target_os = "linux")]
    #[test]
    fn timed_out_systemd_queries_keep_the_start_ambiguous() {
        use std::os::unix::fs::PermissionsExt;
        let dir = tempfile::tempdir().unwrap();
        let run = dir.path().join("systemd-run");
        let ctl = dir.path().join("systemctl");
        fs::write(&run, "#!/bin/sh\nexec /bin/sleep 30\n").unwrap();
        fs::write(
            &ctl,
            "#!/bin/sh\nprintf 'LoadState=loaded\\nActiveState=active\\nJob=\\n'\n",
        )
        .unwrap();
        for path in [&run, &ctl] {
            fs::set_permissions(path, fs::Permissions::from_mode(0o755)).unwrap();
        }
        let mut environment = mj_harness_install::login_environment::Environment::new();
        environment.insert("PATH".into(), dir.path().to_string_lossy().into_owned());
        let waiter = host_daemon_command_with_scope(
            Some(environment.clone()),
            Some((run.clone(), dir.path().to_path_buf())),
            SystemdOomSupport::default(),
            None,
        )
        .unwrap();
        let timeout = Duration::from_millis(300);
        let started = Instant::now();
        let outcome = launch_waiter_service_with_timeouts(
            &waiter,
            Some(&environment),
            &run,
            dir.path(),
            &dir.path().join("log"),
            WaiterServiceSettings {
                oom_policy: false,
                timeouts: (timeout, timeout),
            },
            None,
        )
        .unwrap();
        assert!(matches!(outcome, WaiterServiceOutcome::Unknown { .. }));
        assert!(started.elapsed() < Duration::from_secs(5));

        fs::write(
            &ctl,
            "#!/bin/sh\nprintf 'LoadState=not-found\\nActiveState=inactive\\nJob=\\n'\n",
        )
        .unwrap();
        let outcome = launch_waiter_service_with_timeouts(
            &waiter,
            Some(&environment),
            &run,
            dir.path(),
            &dir.path().join("log"),
            WaiterServiceSettings {
                oom_policy: false,
                timeouts: (timeout, timeout),
            },
            None,
        )
        .unwrap();
        assert!(matches!(outcome, WaiterServiceOutcome::Unknown { .. }));

        // A successful start whose MainPID query stalls has an unknown PID,
        // not a dead unit.
        fs::write(&run, "#!/bin/sh\nexit 0\n").unwrap();
        fs::write(&ctl, "#!/bin/sh\nexec /bin/sleep 30\n").unwrap();
        let started = Instant::now();
        let outcome = launch_waiter_service_with_timeouts(
            &waiter,
            Some(&environment),
            &run,
            dir.path(),
            &dir.path().join("log"),
            WaiterServiceSettings {
                oom_policy: false,
                timeouts: (timeout, timeout),
            },
            None,
        )
        .unwrap();
        assert!(matches!(
            outcome,
            WaiterServiceOutcome::Accepted { pid: None, .. }
        ));
        assert!(started.elapsed() < Duration::from_secs(5));
    }

    // Hard-won: #1718: an unknown MainPID masked a later exited unit.
    #[cfg(target_os = "linux")]
    #[tokio::test]
    async fn unknown_waiter_rechecks_unit_on_each_liveness_poll() {
        use std::os::unix::fs::PermissionsExt;
        let dir = tempfile::tempdir().unwrap();
        let ctl = dir.path().join("systemctl");
        let state = dir.path().join("state");
        fs::write(&ctl, "#!/bin/sh\n/bin/cat \"$MJ_TEST_UNIT_STATE\"\n").unwrap();
        fs::set_permissions(&ctl, fs::Permissions::from_mode(0o755)).unwrap();
        let mut environment = ServiceEnvironment::new();
        environment.insert("PATH".into(), dir.path().as_os_str().to_owned());
        environment.insert("MJ_TEST_UNIT_STATE".into(), state.as_os_str().to_owned());
        let launched = LaunchedDaemon {
            pid: 0,
            log_offset: 0,
            container: None,
            service_unit: Some(("mj-daemon-test".into(), dir.path().into(), environment)),

            service_pid_unknown: true,

            started_at: None,

            prior_daemon_logs: HashSet::new(),
            launch_id: None,
        };
        fs::write(&state, "LoadState=loaded\nActiveState=active\nJob=\n").unwrap();
        assert!(launched.is_alive().await);
        for reply in [
            "LoadState=loaded\nActiveState=inactive\nJob=\n",
            "LoadState=loaded\nActiveState=failed\nJob=\n",
            "LoadState=not-found\nActiveState=inactive\nJob=\n",
        ] {
            fs::write(&state, reply).unwrap();
            assert!(!launched.is_alive().await, "{reply}");
        }
    }

    // Hard-won: #1718: cleanup tried stopping units already collected by systemd.
    #[cfg(target_os = "linux")]
    #[tokio::test]
    async fn failed_waiter_stops_only_a_still_loaded_service() {
        use std::os::unix::fs::PermissionsExt;
        let dir = tempfile::tempdir().unwrap();
        let ctl = dir.path().join("systemctl");
        let state = dir.path().join("state");
        let stopped = dir.path().join("stopped");
        fs::write(&ctl, "#!/bin/sh\ncase \"$*\" in *show*) /bin/cat \"$MJ_TEST_UNIT_STATE\";; *stop*) : > \"$MJ_TEST_STOPPED\";; esac\n").unwrap();
        fs::set_permissions(&ctl, fs::Permissions::from_mode(0o755)).unwrap();
        let mut environment = ServiceEnvironment::new();
        environment.insert("PATH".into(), dir.path().as_os_str().to_owned());
        environment.insert("MJ_TEST_UNIT_STATE".into(), state.as_os_str().to_owned());
        environment.insert("MJ_TEST_STOPPED".into(), stopped.as_os_str().to_owned());
        let launched = LaunchedDaemon {
            pid: 0,
            log_offset: 0,
            container: None,
            service_unit: Some(("mj-daemon-test".into(), dir.path().into(), environment)),

            service_pid_unknown: true,

            started_at: None,

            prior_daemon_logs: HashSet::new(),
            launch_id: None,
        };
        fs::write(&state, "not-found\n").unwrap();
        launched.stop_failed_service().await;
        assert!(!stopped.exists());
        fs::write(&state, "loaded\n").unwrap();
        launched.stop_failed_service().await;
        assert!(stopped.exists());
    }

    #[cfg(target_os = "linux")]
    #[tokio::test]
    async fn failed_waiter_service_cleanup_bounds_show_and_stop() {
        use std::os::unix::fs::PermissionsExt;
        let dir = tempfile::tempdir().unwrap();
        let ctl = dir.path().join("systemctl");
        fs::write(&ctl, "").unwrap();
        fs::set_permissions(&ctl, fs::Permissions::from_mode(0o755)).unwrap();
        let mut environment = ServiceEnvironment::new();
        environment.insert("PATH".into(), dir.path().as_os_str().to_owned());
        let marker = dir.path().join("reached");
        environment.insert("MJ_TEST_REACHED".into(), marker.as_os_str().to_owned());
        let launched = LaunchedDaemon {
            pid: 0,
            log_offset: 0,
            container: None,
            service_unit: Some(("mj-daemon-test".into(), dir.path().into(), environment)),
            service_pid_unknown: true,
            started_at: None,
            prior_daemon_logs: HashSet::new(),
            launch_id: None,
        };
        for script in [
            "#!/bin/sh\n: > \"$MJ_TEST_REACHED\"; exec /bin/sleep 30\n",
            "#!/bin/sh\ncase \"$*\" in *show*) echo loaded;; *stop*) : > \"$MJ_TEST_REACHED\"; exec /bin/sleep 30;; esac\n",
        ] {
            fs::write(&ctl, script).unwrap();
            tokio::time::timeout(
                SYSTEMD_QUERY_TIMEOUT + Duration::from_secs(3),
                launched.stop_failed_service(),
            )
            .await
            .expect("service cleanup did not time out");
            assert!(
                marker.exists(),
                "systemctl did not reach the stalled operation"
            );
            fs::remove_file(&marker).unwrap();
        }
    }

    // Hard-won: #1718: systemd created daemon logs with permissive default mode.
    #[cfg(target_os = "linux")]
    #[test]
    fn service_prepares_owner_only_log_before_start() {
        use std::os::unix::fs::PermissionsExt;
        let dir = tempfile::tempdir().unwrap();
        let log = dir.path().join("new").join("daemon.log");
        prepare_daemon_log(&log).unwrap();
        assert_eq!(
            fs::metadata(&log).unwrap().permissions().mode() & 0o777,
            0o600
        );
        fs::set_permissions(&log, fs::Permissions::from_mode(0o644)).unwrap();
        prepare_daemon_log(&log).unwrap();
        assert_eq!(
            fs::metadata(log).unwrap().permissions().mode() & 0o777,
            0o600
        );
    }

    // Hard-won: #1718: failed or malformed MainPID queries were mistaken for exit.
    #[cfg(target_os = "linux")]
    #[tokio::test]
    async fn unknown_systemd_main_pid_keeps_waiting_without_stopping_the_unit() {
        use std::os::unix::fs::PermissionsExt;
        let dir = tempfile::tempdir().unwrap();
        let run = dir.path().join("systemd-run");
        let ctl = dir.path().join("systemctl");
        fs::write(&run, "#!/bin/sh\nexit 0\n").unwrap();
        fs::set_permissions(&run, fs::Permissions::from_mode(0o755)).unwrap();
        let mut env = mj_harness_install::login_environment::Environment::new();
        env.insert("PATH".into(), dir.path().to_string_lossy().into_owned());
        let waiter = host_daemon_command_with_scope(
            Some(env.clone()),
            Some((run.clone(), dir.path().into())),
            SystemdOomSupport::default(),
            None,
        )
        .unwrap();
        for script in [
            Some("#!/bin/sh\nprintf 'invalid\\n'\n"),
            Some("#!/bin/sh\nexit 1\n"),
            None,
        ] {
            if let Some(script) = script {
                fs::write(&ctl, script).unwrap();
                fs::set_permissions(&ctl, fs::Permissions::from_mode(0o755)).unwrap();
            } else {
                fs::remove_file(&ctl).unwrap();
            }
            let WaiterServiceOutcome::Accepted {
                pid,
                unit,
                environment,
            } = launch_waiter_service(
                &waiter,
                Some(&env),
                &run,
                dir.path(),
                &dir.path().join("log"),
                false,
                None,
            )
            .unwrap()
            else {
                panic!("expected an accepted service")
            };
            assert_eq!(pid, None);
            let launched = LaunchedDaemon {
                pid: 0,
                log_offset: 0,
                container: None,
                service_unit: Some((unit, dir.path().into(), environment)),

                service_pid_unknown: true,

                started_at: None,

                prior_daemon_logs: HashSet::new(),
                launch_id: None,
            };
            assert!(launched.is_alive().await);
        }
    }

    // Hard-won: #1718: systemd expanded literal path components in waiter arguments.
    #[cfg(target_os = "linux")]
    #[test]
    fn waiter_service_escapes_literal_data_directory_arguments() {
        use std::os::unix::fs::PermissionsExt;
        let dir = tempfile::tempdir().unwrap();
        let run = dir.path().join("systemd-run");
        let ctl = dir.path().join("systemctl");
        let capture = dir.path().join("args");
        fs::write(
            &run,
            "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$MJ_TEST_CAPTURE\"\n",
        )
        .unwrap();
        fs::write(&ctl, "#!/bin/sh\nprintf '123\\n'\n").unwrap();
        for path in [&run, &ctl] {
            fs::set_permissions(path, fs::Permissions::from_mode(0o755)).unwrap();
        }
        let mut env = mj_harness_install::login_environment::Environment::new();
        env.insert("PATH".into(), dir.path().to_string_lossy().into_owned());
        env.insert(
            "MJ_TEST_CAPTURE".into(),
            capture.to_string_lossy().into_owned(),
        );
        let data = dir.path().join("${HOME}").join("%h");
        env.insert("MJ_DATA_DIR".into(), data.to_string_lossy().into_owned());
        let mut waiter = std::process::Command::new("/bin/true");
        waiter
            .args(["daemon-wait-exit", "--exit-dir"])
            .arg(data.join("daemon-exits"))
            .current_dir(dir.path());
        launch_waiter_service(
            &waiter,
            Some(&env),
            &run,
            dir.path(),
            &dir.path().join("log"),
            false,
            None,
        )
        .unwrap();
        let args = fs::read_to_string(capture).unwrap();
        assert!(args.lines().any(|line| {
            line == data
                .join("daemon-exits")
                .to_string_lossy()
                .replace('$', "$$")
                .replace('%', "%%")
        }));
    }

    // Hard-won: #1524: a session-launched daemon inherited staged profile homes.
    #[cfg(unix)]
    #[test]
    fn host_daemon_environment_restores_login_and_preserves_instance() {
        const CHILD: &str = "MJ_TEST_DAEMON_ENVIRONMENT_CHILD";
        const TEST: &str =
            "daemon::tests::host_daemon_environment_restores_login_and_preserves_instance";
        if let Ok(mode) = std::env::var(CHILD) {
            let mut command = std::process::Command::new("/usr/bin/env");
            configure_host_daemon_environment(
                &mut command,
                host_daemon_login_environment().unwrap(),
            )
            .unwrap();
            let output = mj_core::subprocess::run_with_input(&mut command, b"").unwrap();
            assert!(output.status.success());
            let output = String::from_utf8(output.stdout).unwrap();
            let environment: std::collections::BTreeMap<_, _> = output
                .lines()
                .filter_map(|line| line.split_once('='))
                .collect();
            for name in ["MJ_CONFIG_DIR", "MJ_DATA_DIR", "MJ_INSTANCE"] {
                let expected = if name == "MJ_INSTANCE" {
                    std::env::var(name).unwrap()
                } else {
                    std::path::absolute(std::env::var_os(name).unwrap())
                        .unwrap()
                        .to_str()
                        .unwrap()
                        .to_owned()
                };
                assert_eq!(environment.get(name).copied(), Some(expected.as_str()));
            }
            if mode == "session"
                || mj_core::daemon_ancestry::worker_ancestor(std::process::id()).is_some()
            {
                for name in [
                    "MJ_SESSION_ID",
                    "MJ_SESSION_BASH_ENV",
                    "MJ_PROFILE_CUSTOM",
                    "BASH_ENV",
                ] {
                    assert!(!environment.contains_key(name), "leaked {name}");
                }
                assert_ne!(environment.get("CODEX_HOME"), Some(&"/session/profile"));
                assert_ne!(environment.get("HOME"), Some(&"/session/home"));
                assert_ne!(environment.get("TMPDIR"), Some(&"/session/tmp"));
            } else {
                assert_eq!(environment.get("CODEX_HOME"), Some(&"/user/custom-codex"));
            }
            assert_eq!(
                command.get_current_dir(),
                Some(
                    std::path::absolute(DataLayout::current().root())
                        .unwrap()
                        .as_path()
                )
            );
            return;
        }
        let directory = tempfile::tempdir().unwrap();
        std::fs::create_dir(directory.path().join("data")).unwrap();
        for mode in ["session", "ordinary"] {
            let mut command = std::process::Command::new(std::env::current_exe().unwrap());
            command
                .args(["--exact", TEST])
                .env(CHILD, mode)
                .current_dir(directory.path())
                .env("MJ_CONFIG_DIR", "config")
                .env("MJ_DATA_DIR", "data")
                .env("MJ_INSTANCE", "1524-daemon-env")
                .env_remove("MJ_SESSION_ID")
                .env_remove("MJ_SESSION_BASH_ENV")
                .env("CODEX_HOME", "/user/custom-codex");
            if mode == "session" {
                command
                    .env("MJ_SESSION_ID", "old-worker-session")
                    .env("MJ_SESSION_BASH_ENV", "/session/bash-env")
                    .env("MJ_PROFILE_CUSTOM", "profile-value")
                    .env("CODEX_HOME", "/session/profile")
                    .env("HOME", "/session/home")
                    .env("TMPDIR", "/session/tmp")
                    .env("BASH_ENV", "/session/bash-env");
            }
            let output = mj_core::subprocess::run_with_input(&mut command, b"").unwrap();
            assert!(
                output.status.success(),
                "{}\n{}",
                String::from_utf8_lossy(&output.stdout),
                String::from_utf8_lossy(&output.stderr)
            );
        }
    }

    // Hard-won: an isolated reliability daemon discovered the user's real profiles.
    #[cfg(unix)]
    #[test]
    fn isolated_daemon_environment_does_not_discover_account_homes() {
        const CHILD: &str = "MJ_TEST_ISOLATED_DISCOVERY";
        const TEST: &str =
            "daemon::tests::isolated_daemon_environment_does_not_discover_account_homes";
        if std::env::var_os(CHILD).is_some() {
            assert!(host_daemon_login_environment().unwrap().is_none());
            let home = PathBuf::from(std::env::var_os("HOME").unwrap());
            let homes = mj_setup::setup::discover_profiles(&mj_core::targets::ProcessExecutor);
            assert!(
                homes
                    .iter()
                    .any(|profile| profile.path == home.join(".claude"))
            );
            assert!(
                homes.iter().all(|profile| profile.path.starts_with(&home)),
                "{homes:?}"
            );
            return;
        }
        assert!(!restore_daemon_login(false, true, || true));
        assert!(restore_daemon_login(true, true, || true));
        assert!(restore_daemon_login(false, false, || true));
        let directory = tempfile::tempdir().unwrap();
        let home = directory.path().join("home");
        fs::create_dir_all(home.join(".claude")).unwrap();
        fs::create_dir_all(directory.path().join("data")).unwrap();
        let mut command = std::process::Command::new(std::env::current_exe().unwrap());
        command
            .env_clear()
            .env("HOME", &home)
            .env("PATH", directory.path())
            .env("MJ_CONFIG_DIR", directory.path().join("config"))
            .env("MJ_DATA_DIR", directory.path().join("data"))
            .env(CHILD, "1")
            .args(["--exact", TEST]);
        let output = mj_core::subprocess::run_with_input(&mut command, b"").unwrap();
        assert!(
            output.status.success(),
            "{}\n{}",
            String::from_utf8_lossy(&output.stdout),
            String::from_utf8_lossy(&output.stderr)
        );
    }

    #[cfg(target_os = "linux")]
    #[test]
    fn detached_daemon_can_launch_after_its_client_binary_is_removed() {
        const STAGE: &str = "MJ_TEST_REMOVED_DAEMON_EXECUTABLE";
        const TEST: &str =
            "daemon::tests::detached_daemon_can_launch_after_its_client_binary_is_removed";
        if let Some(directory) = std::env::var_os(STAGE) {
            let directory = PathBuf::from(directory);
            if directory.join("client").exists() {
                fs::remove_file(directory.join("client")).unwrap();
                let mut command = std::process::Command::new(daemon_launch_executable().unwrap());
                command.args(["--exact", TEST]);
                mj_core::subprocess::spawn_detached(&mut command, &directory.join("child.log"))
                    .unwrap();
                let deadline = Instant::now() + Duration::from_secs(10);
                while !directory.join("launched").exists() {
                    assert!(Instant::now() < deadline, "detached child did not launch");
                    std::thread::sleep(Duration::from_millis(10));
                }
            } else {
                fs::write(directory.join("launched"), b"ok").unwrap();
            }
            return;
        }
        // Hard-linked beside the test binary rather than copied: a copy's
        // write descriptor is inherited by children other tests fork until
        // they exec, and exec of the copy in that window fails with ETXTBSY.
        let test_binary = std::env::current_exe().unwrap();
        let directory = tempfile::tempdir_in(test_binary.parent().unwrap()).unwrap();
        let executable = directory.path().join("client");
        fs::hard_link(&test_binary, &executable).unwrap();
        let mut command = std::process::Command::new(&executable);
        command.args(["--exact", TEST]).env(STAGE, directory.path());
        let output = mj_core::subprocess::run_with_input(&mut command, b"").unwrap();
        assert!(
            output.status.success(),
            "{}",
            String::from_utf8_lossy(&output.stderr)
        );
        assert!(directory.path().join("launched").exists());
    }
    #[cfg(target_os = "linux")]
    #[tokio::test]
    async fn cancelled_startup_wait_does_not_retain_the_lock() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("daemon-start.lock");
        let owner = acquire_start_guard(path.clone()).await.unwrap();
        let mut waiter = mj_core::runtime::spawn(acquire_start_guard(path.clone()));
        assert!(
            tokio::time::timeout(Duration::from_millis(50), &mut waiter)
                .await
                .is_err()
        );
        waiter.abort();
        assert!(waiter.await.unwrap_err().is_cancelled());
        drop(owner);
        let replacement = tokio::time::timeout(Duration::from_secs(2), acquire_start_guard(path))
            .await
            .unwrap()
            .unwrap();
        drop(replacement);
    }
    /// Clients that only use the running daemon check it side by side, while a
    /// client starting or replacing the daemon excludes all of them, and
    /// they it. This is what lets a burst of reconnecting clients proceed
    /// together yet still wait for a handoff to publish its daemon.
    #[cfg(target_os = "linux")]
    #[tokio::test]
    async fn shared_holds_overlap_and_exclude_a_replacing_client() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("daemon-start.lock");
        let first = acquire_shared_start_guard(path.clone()).await.unwrap();
        let second = tokio::time::timeout(
            Duration::from_secs(2),
            acquire_shared_start_guard(path.clone()),
        )
        .await
        .expect("a second shared hold waited for the first")
        .unwrap();
        let mut replacing = mj_core::runtime::spawn(acquire_start_guard(path.clone()));
        assert!(
            tokio::time::timeout(Duration::from_millis(150), &mut replacing)
                .await
                .is_err(),
            "an exclusive hold was granted beside shared ones"
        );
        drop((first, second));
        let replacing = tokio::time::timeout(Duration::from_secs(2), replacing)
            .await
            .expect("the exclusive hold waited after the shared ones ended")
            .unwrap()
            .unwrap();
        assert!(
            tokio::time::timeout(
                Duration::from_millis(150),
                acquire_shared_start_guard(path.clone())
            )
            .await
            .is_err(),
            "a shared hold was granted while a client was replacing the daemon"
        );
        drop(replacing);
        tokio::time::timeout(Duration::from_secs(2), acquire_shared_start_guard(path))
            .await
            .expect("a shared hold waited after the replacement ended")
            .unwrap();
    }
    // Hard-won: ab8be9d0a: stop decided the daemon was absent while a launcher still held the startup lock.
    #[tokio::test]
    async fn stopping_an_absent_daemon_waits_for_a_launch_in_progress() {
        const CHILD: &str = "MJ_TEST_STOP_WAITS_FOR_DAEMON_LAUNCH";
        const TEST: &str =
            "daemon::tests::stopping_an_absent_daemon_waits_for_a_launch_in_progress";
        if crate::test_support::rerun_in_isolated_child(CHILD, TEST) {
            return;
        }
        let startup = acquire_start_guard(DataLayout::current().daemon_start_lock())
            .await
            .unwrap();
        assert!(!metadata_path().exists());
        assert!(
            tokio::time::timeout(Duration::from_millis(150), stop_instance(false))
                .await
                .is_err(),
            "stop must wait until the launcher finishes before deciding whether the daemon is absent"
        );
        drop(startup);
        assert!(!stop_instance(false).await.unwrap());
    }

    /// The restart holds one guard across its stop and its start. That is only
    /// safe because the lock is not reentrant: a second acquisition inside the
    /// same process blocks exactly as another process would, so a restart that
    /// called `connect_or_start` again would wait on itself until the deadline.
    #[cfg(target_os = "linux")]
    #[tokio::test]
    async fn the_startup_lock_is_not_reentrant_within_one_process() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("daemon-start.lock");
        let held = acquire_start_guard(path.clone()).await.unwrap();
        assert!(
            tokio::time::timeout(
                Duration::from_millis(100),
                acquire_start_guard(path.clone())
            )
            .await
            .is_err(),
            "a second acquisition in this process must block while the first is held"
        );
        drop(held);
        tokio::time::timeout(Duration::from_secs(2), acquire_start_guard(path))
            .await
            .unwrap()
            .unwrap();
    }
    /// The keep-alive is a timer, not a user action. It used to call
    /// `connect_or_start`, which is how a daemon stopped by a restart came
    /// back on the attached client's older build before the restart could
    /// start its own.
    // Hard-won: cbbc2e0d: the unattended keep-alive restarted a daemon from a stale client executable.
    #[cfg(target_os = "linux")]
    #[tokio::test]
    async fn the_attachment_keep_alive_reports_a_missing_daemon_without_starting_one() {
        const CHILD: &str = "MJ_TEST_KEEP_ALIVE_NEVER_STARTS_A_DAEMON";
        const TEST: &str = "daemon::tests::the_attachment_keep_alive_reports_a_missing_daemon_without_starting_one";
        if crate::test_support::rerun_in_isolated_child(CHILD, TEST) {
            return;
        }
        assert!(
            !metadata_path().exists(),
            "this isolated store starts without a daemon"
        );
        let cancellation = CancellationToken::new();
        let attachment = maintain_attachment("keep-alive-test".to_owned(), cancellation.clone());
        let mut presence = attachment.presence.clone();
        tokio::time::timeout(Duration::from_secs(20), presence.changed())
            .await
            .expect("the keep-alive reports within a few ticks")
            .expect("the keep-alive is still running");
        assert!(
            matches!(&*presence.borrow(), DaemonPresence::Missing(_)),
            "a missing daemon must be reported, not replaced"
        );
        cancellation.cancel();
        attachment.task.await.unwrap();
        // Starting a daemon begins by taking the startup lock, which creates
        // this file. Its absence is the proof that no start was attempted;
        // the missing metadata alone would only prove none succeeded.
        assert!(
            !DataLayout::current().daemon_start_lock().exists(),
            "the keep-alive must never attempt to start a daemon"
        );
        assert!(
            !metadata_path().exists(),
            "the keep-alive must never start a daemon"
        );
    }
    // Hard-won: 2be31d67: restart stopped the old daemon before discovering the replacement config was invalid.
    #[test]
    fn a_configuration_the_new_daemon_cannot_read_refuses_the_replacement() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("config.toml");
        fs::write(
            &path,
            format!(
                "version = {}\n\n[profiles.codex]\nkind = \"codex\"\nhome = \"/home/me/.codex\"\n\n\
                 [profiles.codex.environment]\nFAKE_TOKEN = {{ from_secret = \"\" }}\n",
                mj_core::config::CONFIG_VERSION
            ),
        )
        .unwrap();
        let error = ensure_config_loads(&path, "restarted")
            .unwrap_err()
            .to_string();
        assert!(error.contains("from_secret names nothing"), "{error}");
        assert!(error.contains("was not restarted"), "{error}");
    }

    // Hard-won: 871a4d9b: an unusable profile credential prevented a replacement that should leave other profiles available.
    #[test]
    fn a_profile_that_cannot_start_does_not_refuse_the_replacement() {
        // The reported failure: a Codex home that authenticates with an API key
        // that neither the profile nor the environment supplies, beside a
        // secret that is not defined. Either makes only that profile unusable;
        // the new daemon reads the configuration and keeps every other profile
        // working.
        let directory = tempfile::tempdir().unwrap();
        let home = directory.path().join("codex");
        fs::create_dir(&home).unwrap();
        fs::write(
            home.join("config.toml"),
            "model_provider = 'deepseek'\n[model_providers.deepseek]\nname = 'DeepSeek'\n\
             base_url = 'https://api.deepseek.com'\nwire_api = 'responses'\nenv_key = 'MJ_TEST_UNSET_PROVIDER_KEY'\n",
        )
        .unwrap();
        let path = directory.path().join("config.toml");
        fs::write(
            &path,
            format!(
                "version = {}\n\n[profiles.codex]\nkind = \"codex\"\nhome = {:?}\n\n\
                 [profiles.other]\nkind = \"codex\"\nhome = \"/home/me/.codex\"\n\n\
                 [profiles.other.environment]\nFAKE_TOKEN = {{ from_secret = \"FAKE_TOKEN\" }}\n",
                mj_core::config::CONFIG_VERSION,
                home.to_string_lossy()
            ),
        )
        .unwrap();
        ensure_config_loads(&path, "replaced").unwrap();
        let config = mj_core::config::Config::load_from(&path).unwrap();
        let error = config.profiles["codex"]
            .ensure_ready("codex")
            .unwrap_err()
            .to_string();
        assert!(
            error.contains(
                "MJ_TEST_UNSET_PROVIDER_KEY = { from_secret = \"MJ_TEST_UNSET_PROVIDER_KEY\" }"
            ),
            "{error}"
        );
        let error = format!(
            "{:#}",
            config.profiles["other"].ensure_ready("other").unwrap_err()
        );
        assert!(error.contains("FAKE_TOKEN = { from_secret"), "{error}");
        assert!(error.contains("secrets.toml"), "{error}");
    }
    fn test_daemon_identity(build_version: &str) -> DaemonIdentity {
        DaemonIdentity {
            instance_id: "test-instance".to_owned(),
            build_version: build_version.to_owned(),
            placement: DaemonPlacement::Host,
        }
    }
    #[test]
    fn a_restart_onto_this_build_succeeds_and_says_so() {
        let verdict = restart_verdict(4242, &test_daemon_identity("2.0.0"), Some(true)).unwrap();
        assert_eq!(
            verdict,
            RestartedDaemon {
                pid: 4242,
                runs_this_build: Some(true)
            }
        );
    }
    #[test]
    fn a_restart_that_cannot_identify_the_daemon_succeeds_without_the_guarantee() {
        let verdict = restart_verdict(7, &test_daemon_identity("2.0.0"), None).unwrap();
        assert_eq!(
            verdict,
            RestartedDaemon {
                pid: 7,
                runs_this_build: None
            }
        );
    }
    // Hard-won: ef16209e: restart reported success after another client relaunched the old executable.
    #[test]
    fn a_restart_onto_another_build_fails_and_names_both_builds() {
        let other = format!("1.0.0+{}", "b".repeat(40));
        let error = restart_verdict(99, &test_daemon_identity(&other), Some(false))
            .unwrap_err()
            .to_string();
        assert!(error.contains("99"), "{error}");
        assert!(error.contains("1.0.0+bbbbbbbb"), "{error}");
        assert!(error.contains("not this build"), "{error}");
        assert!(error.contains("mj daemon restart"), "{error}");
    }
    // Hard-won: b7ced524: startup was reported failed after eight seconds while the live daemon was still initializing.
    #[tokio::test(start_paused = true)]
    async fn slow_startup_is_awaited_rather_than_reported_as_a_failure() {
        use std::cell::Cell;

        let attempts = Cell::new(0usize);
        let announced = Cell::new(None);
        let started = tokio::time::Instant::now();
        let outcome = wait_for_ready_daemon(
            || async { true },
            || {
                attempts.set(attempts.get() + 1);
                let ready =
                    tokio::time::Instant::now().duration_since(started) >= Duration::from_secs(75);
                async move {
                    if ready {
                        Ok("client")
                    } else {
                        Err(anyhow!("connection refused"))
                    }
                }
            },
            |waited| announced.set(Some(waited)),
        )
        .await;
        assert!(matches!(outcome, StartupOutcome::Ready("client")));
        let waited = tokio::time::Instant::now().duration_since(started);
        assert!(
            waited > START_NOTICE_DELAY && waited < START_TIMEOUT,
            "the test must cross the notice delay without reaching the bound, but waited {waited:?}"
        );
        assert!(announced.get().is_some(), "a long wait must say so");
        assert!(
            waited >= Duration::from_secs(75),
            "a migration may exceed the old 60-second bound"
        );
    }

    #[tokio::test]
    async fn failed_launch_reports_its_diagnostic_log_and_only_its_stderr() {
        let directory = tempfile::tempdir().unwrap();
        let logs = directory.path().join("logs");
        fs::create_dir(&logs).unwrap();
        let stderr = directory.path().join("daemon.log");
        let old = "old launch must not appear\n";
        fs::write(&stderr, format!("{old}this launch's stderr\n")).unwrap();
        fs::write(
            logs.join("mj-daemon-20260930T000000.000Z-8.log"),
            "another daemon's diagnostics",
        )
        .unwrap();
        let diagnostics = logs.join("mj-daemon-20260930T000000.000Z-7.log");
        fs::write(
            &diagnostics,
            format!(
                "{}\nERROR invalid project path\n",
                "startup line\n".repeat(10_000)
            ),
        )
        .unwrap();
        let launched = LaunchedDaemon {
            pid: 7,
            log_offset: old.len() as u64,
            container: None,
            service_unit: None,

            service_pid_unknown: false,

            started_at: None,

            prior_daemon_logs: HashSet::new(),
            launch_id: None,
        };
        let (path, output) = launched.output_since_launch(&stderr).await;
        assert_eq!(path, diagnostics);
        assert!(output.contains("ERROR invalid project path"));
        assert!(output.contains("this launch's stderr"));
        assert!(!output.contains("old launch"));
        assert!(!output.contains("another daemon"));
        assert!(output.len() < 1024);
        let message = format!(
            "{:#}",
            launched.failure("startup timed out".into(), output, &path)
        );
        assert!(message.contains(&diagnostics.display().to_string()));
    }

    #[tokio::test]
    async fn launch_output_excludes_reused_pid_logs_but_preserves_exit_and_stderr() {
        let directory = tempfile::tempdir().unwrap();
        let logs = directory.path().join("logs");
        fs::create_dir(&logs).unwrap();
        let stderr = directory.path().join("daemon.log");
        fs::write(&stderr, "detached stderr").unwrap();
        let id = "c".repeat(64);
        let record = DaemonExitRecord {
            schema: mj_core::daemon_exit::DAEMON_EXIT_SCHEMA,
            pid: 42,
            waiter_pid: None,
            launch_id: Some(id.clone()),
            log_file: None,
            exited_at: String::new(),
            exit_code: Some(3),
            signal: None,
            signal_name: None,
            core_dumped: None,
        };
        mj_core::daemon_exit::write_daemon_exit_record(
            &daemon_exits_dir(directory.path()),
            &record,
        )
        .unwrap();
        let old = logs.join("mj-daemon-20260930T000000.122Z-42.log");
        let same = logs.join("mj-daemon-20260930T000000.123Z-42.log");
        let future = logs.join("mj-daemon-20260930T000005.000Z-42.log");
        for path in [&old, &same, &future] {
            fs::write(path, "unrelated old daemon").unwrap();
        }
        let mut prior = mj_client::logging::existing_daemon_log_names(directory.path());
        prior.remove(old.file_name().unwrap());
        let launched = LaunchedDaemon {
            pid: 0,
            log_offset: 0,
            container: None,
            service_unit: None,
            service_pid_unknown: true,
            launch_id: Some(id),
            started_at: Some(
                chrono::DateTime::parse_from_rfc3339("2026-09-30T00:00:00.123456Z")
                    .unwrap()
                    .with_timezone(&chrono::Utc),
            ),
            prior_daemon_logs: prior,
        };
        let (path, output) = launched.output_since_launch(&stderr).await;
        assert_eq!(path, stderr);
        assert!(output.contains("detached stderr") && output.contains("exited with status 3"));
        assert!(!output.contains("unrelated old daemon"));
        let current = logs.join("mj-daemon-20260930T000000.124Z-42.log");
        fs::write(&current, "current daemon diagnostics").unwrap();
        let (path, output) = launched.output_since_launch(&stderr).await;
        assert_eq!(path, current);
        assert!(
            output.contains("current daemon diagnostics")
                && output.contains("detached stderr")
                && output.contains("exited with status 3")
        );
        assert!(!output.contains("unrelated old daemon"));
    }

    #[tokio::test]
    async fn unknown_waiter_pid_uses_only_matching_launch_sidecar_log() {
        let directory = tempfile::tempdir().unwrap();
        let layout = DataLayout::at(directory.path());
        fs::create_dir(layout.logs_dir()).unwrap();
        let stderr = directory.path().join("daemon.log");
        fs::write(&stderr, "detached stderr").unwrap();
        let named = layout
            .logs_dir()
            .join("mj-daemon-20260930T000000.000Z-42.log");
        fs::write(&named, "matching daemon trace").unwrap();
        fs::write(
            layout
                .logs_dir()
                .join("mj-daemon-20260930T000001.000Z-43.log"),
            "unrelated trace",
        )
        .unwrap();
        let id = "a".repeat(64);
        let mut sidecar = mj_core::daemon_exit::DaemonLaunch {
            pid: 42,
            launch_id: id.clone(),
            log_file: Some(named.file_name().unwrap().to_str().unwrap().to_owned()),
        };
        fs::write(
            layout.daemon_launch_sidecar(),
            serde_json::to_vec(&sidecar).unwrap(),
        )
        .unwrap();
        let launched = LaunchedDaemon {
            pid: 0,
            log_offset: 0,
            container: None,
            service_unit: None,
            service_pid_unknown: true,
            launch_id: Some(id.clone()),
            started_at: None,
            prior_daemon_logs: HashSet::new(),
        };
        let (path, output) = launched.output_since_launch(&stderr).await;
        assert_eq!(path, named);
        assert!(output.contains("matching daemon trace") && output.contains("detached stderr"));
        assert!(!output.contains("unrelated trace"));

        sidecar.launch_id = "b".repeat(64);
        fs::write(
            layout.daemon_launch_sidecar(),
            serde_json::to_vec(&sidecar).unwrap(),
        )
        .unwrap();
        assert_eq!(
            launch_diagnostics(directory.path(), Some(&id), 0, None, &HashSet::new()).unwrap(),
            (None, None)
        );

        sidecar.launch_id = id.clone();
        sidecar.log_file = Some("mj-daemon-20260930T000002.000Z-42.log".into());
        fs::write(
            layout.daemon_launch_sidecar(),
            serde_json::to_vec(&sidecar).unwrap(),
        )
        .unwrap();
        assert_eq!(
            launch_diagnostics(directory.path(), Some(&id), 0, None, &HashSet::new()).unwrap(),
            (None, None)
        );

        sidecar.log_file = None;
        fs::write(
            layout.daemon_launch_sidecar(),
            serde_json::to_vec(&sidecar).unwrap(),
        )
        .unwrap();
        assert_eq!(
            launch_diagnostics(directory.path(), Some(&id), 0, None, &HashSet::new()).unwrap(),
            (Some(named), None)
        );
        let exit = DaemonExitRecord {
            schema: mj_core::daemon_exit::DAEMON_EXIT_SCHEMA,
            pid: 42,
            waiter_pid: None,
            launch_id: Some(id.clone()),
            log_file: None,
            exited_at: String::new(),
            exit_code: Some(3),
            signal: None,
            signal_name: None,
            core_dumped: None,
        };
        mj_core::daemon_exit::write_daemon_exit_record(&layout.daemon_exits_dir(), &exit).unwrap();
        let (_, recorded) =
            launch_diagnostics(directory.path(), Some(&id), 0, None, &HashSet::new()).unwrap();
        assert_eq!(recorded, Some(exit));
    }

    #[tokio::test]
    async fn unknown_waiter_pid_uses_its_launch_exit_record_and_daemon_log() {
        let directory = tempfile::tempdir().unwrap();
        let logs = directory.path().join("logs");
        fs::create_dir(&logs).unwrap();
        let stderr = directory.path().join("daemon.log");
        fs::write(&stderr, "").unwrap();
        let diagnostics = logs.join("mj-daemon-20260930T000000.000Z-42.log");
        fs::write(&diagnostics, "daemon startup failed").unwrap();
        let id = "a".repeat(64);
        let mut record = DaemonExitRecord {
            schema: mj_core::daemon_exit::DAEMON_EXIT_SCHEMA,
            pid: 42,
            waiter_pid: Some(77),
            launch_id: Some(id.clone()),
            log_file: None,
            exited_at: String::new(),
            exit_code: Some(3),
            signal: None,
            signal_name: None,
            core_dumped: None,
        };
        let exit_dir = daemon_exits_dir(directory.path());
        let record_path =
            mj_core::daemon_exit::write_daemon_exit_record(&exit_dir, &record).unwrap();
        let launched = LaunchedDaemon {
            pid: 0,
            log_offset: 0,
            container: None,
            service_unit: None,
            service_pid_unknown: true,
            started_at: None,
            prior_daemon_logs: HashSet::new(),
            launch_id: Some(id.clone()),
        };
        let (path, output) = launched.output_since_launch(&stderr).await;
        assert_eq!(path, diagnostics);
        assert!(output.contains("daemon startup failed"));
        assert!(output.contains("exited with status 3"));

        // A scope launcher may have a different PID from the named daemon log.
        let named = logs.join("mj-daemon-20260930T000000.000Z-99.log");
        fs::write(&named, "named daemon log").unwrap();
        record.log_file = Some(named.file_name().unwrap().to_str().unwrap().to_owned());
        fs::write(&record_path, serde_json::to_vec(&record).unwrap()).unwrap();
        let (path, output) = launched.output_since_launch(&stderr).await;
        assert_eq!(path, named);
        assert!(output.contains("named daemon log") && output.contains("exited with status 3"));

        record.launch_id = Some("b".repeat(64));
        fs::write(&record_path, serde_json::to_vec(&record).unwrap()).unwrap();
        assert_eq!(
            launch_diagnostics(directory.path(), Some(&id), 0, None, &HashSet::new()).unwrap(),
            (None, None)
        );
    }

    #[test]
    fn legacy_exit_diagnostics_use_the_named_log() {
        let directory = tempfile::tempdir().unwrap();
        let logs = directory.path().join("logs");
        fs::create_dir(&logs).unwrap();
        let actual = logs.join("mj-daemon-20260930T000000.000Z-42.log");
        let other = logs.join("mj-daemon-20260930T000001.000Z-42.log");
        fs::write(&actual, "actual").unwrap();
        fs::write(&other, "other").unwrap();
        let record = DaemonExitRecord {
            schema: mj_core::daemon_exit::DAEMON_EXIT_SCHEMA,
            pid: 42,
            waiter_pid: Some(u32::MAX),
            launch_id: None,
            log_file: Some(actual.file_name().unwrap().to_str().unwrap().to_owned()),
            exited_at: String::new(),
            exit_code: Some(3),
            signal: None,
            signal_name: None,
            core_dumped: None,
        };
        mj_core::daemon_exit::write_daemon_exit_record(
            &daemon_exits_dir(directory.path()),
            &record,
        )
        .unwrap();
        assert_eq!(
            launch_diagnostics(directory.path(), None, u32::MAX, None, &HashSet::new()).unwrap(),
            (Some(actual), Some(record))
        );
    }

    #[test]
    fn launch_diagnostics_does_not_match_old_records_or_logs_by_reused_waiter_pid() {
        let directory = tempfile::tempdir().unwrap();
        let logs = directory.path().join("logs");
        fs::create_dir(&logs).unwrap();
        let pid = u32::MAX;
        let old_log = logs.join(format!("mj-daemon-20260930T000000.000Z-{pid}.log"));
        fs::write(&old_log, "old daemon").unwrap();
        let exit_dir = daemon_exits_dir(directory.path());
        let mut record = DaemonExitRecord {
            schema: mj_core::daemon_exit::DAEMON_EXIT_SCHEMA,
            pid: 42,
            waiter_pid: Some(pid),
            launch_id: None,
            log_file: None,
            exited_at: String::new(),
            exit_code: Some(3),
            signal: None,
            signal_name: None,
            core_dumped: None,
        };
        mj_core::daemon_exit::write_daemon_exit_record(&exit_dir, &record).unwrap();
        record.launch_id = Some("a".repeat(64));
        mj_core::daemon_exit::write_daemon_exit_record(&exit_dir, &record).unwrap();
        assert_eq!(
            launch_diagnostics(
                directory.path(),
                Some(&"b".repeat(64)),
                pid,
                None,
                &HashSet::new()
            )
            .unwrap(),
            (None, None)
        );
        assert_eq!(
            launch_diagnostics(directory.path(), None, pid, None, &HashSet::new()).unwrap(),
            (Some(old_log), None)
        );
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn a_launch_that_is_still_starting_uses_its_live_childs_log() {
        let dir = tempfile::tempdir().unwrap();
        let logs = dir.path().join("logs");
        fs::create_dir(&logs).unwrap();
        let stderr = dir.path().join("daemon.log");
        fs::write(&stderr, "").unwrap();
        let mut child = std::process::Command::new("sleep")
            .arg("60")
            .spawn()
            .unwrap();
        let diagnostics = logs.join(format!("mj-daemon-20260930T000000.000Z-{}.log", child.id()));
        fs::write(&diagnostics, "recovering store").unwrap();
        let launched = LaunchedDaemon {
            pid: std::process::id(),
            log_offset: 0,
            container: None,
            service_unit: None,

            service_pid_unknown: false,

            started_at: None,

            prior_daemon_logs: HashSet::new(),
            launch_id: None,
        };
        let (path, output) = launched.output_since_launch(&stderr).await;
        child.kill().unwrap();
        child.wait().unwrap();
        assert_eq!(path, diagnostics);
        assert_eq!(output, "recovering store");
    }

    #[tokio::test]
    async fn a_failure_before_logging_starts_reports_detached_stderr() {
        let directory = tempfile::tempdir().unwrap();
        let stderr = directory.path().join("daemon.log");
        fs::write(&stderr, "failed before logger initialization\n").unwrap();
        let launched = LaunchedDaemon {
            pid: 7,
            log_offset: 0,
            container: None,
            service_unit: None,

            service_pid_unknown: false,

            started_at: None,

            prior_daemon_logs: HashSet::new(),
            launch_id: None,
        };
        let (path, output) = launched.output_since_launch(&stderr).await;
        assert_eq!(path, stderr);
        assert_eq!(output, "failed before logger initialization");
    }

    #[tokio::test(start_paused = true)]
    async fn a_daemon_that_exits_is_reported_at_once() {
        use std::cell::Cell;

        let attempts = Cell::new(0usize);
        let started = tokio::time::Instant::now();
        let outcome: StartupOutcome<()> = wait_for_ready_daemon(
            || async { attempts.get() < 3 },
            || {
                attempts.set(attempts.get() + 1);
                async { Err(anyhow!("connection refused")) }
            },
            |_| panic!("an exit must not wait long enough to announce itself"),
        )
        .await;
        assert!(
            matches!(outcome, StartupOutcome::Exited),
            "an exited daemon must be reported as exited"
        );
        assert!(tokio::time::Instant::now().duration_since(started) < START_NOTICE_DELAY);
    }

    // Hard-won: #1568: a pending probe prevented the startup deadline from firing.
    #[tokio::test(start_paused = true)]
    async fn an_alive_daemon_that_never_answers_stops_at_the_bound() {
        let started = tokio::time::Instant::now();
        let mut attempts = 0;
        let outcome: StartupOutcome<()> = wait_for_ready_daemon(
            || async { true },
            || {
                attempts += 1;
                async move {
                    if attempts == 1 {
                        return Err(anyhow!("connection refused"));
                    }
                    std::future::pending().await
                }
            },
            |_| {},
        )
        .await;
        assert!(matches!(
            outcome,
            StartupOutcome::StillStarting { last_error: Some(error), probe_pending: true }
                if error.to_string() == "connection refused"
        ));
        assert_eq!(attempts, 2);
        assert!((START_TIMEOUT..START_TIMEOUT + RETRY_DELAY).contains(&started.elapsed()));
    }

    #[cfg(any(target_os = "linux", target_os = "macos"))]
    #[test]
    fn development_refresh_detects_workers_installed_or_rebuilt_after_startup() {
        use mj_controller::controller::WorkerBinaryAvailability;

        let directory = tempfile::tempdir().unwrap();
        let worker = directory.path().join("mj-worker");
        let started = UNIX_EPOCH + Duration::from_secs(200);
        let resolve = |arch: &str| {
            anyhow::ensure!(arch == "aarch64" && worker.exists(), "no worker for {arch}");
            Ok(WorkerBinaryAvailability::Local {
                path: worker.clone(),
                source: "test".into(),
            })
        };
        assert!(!development_workers_changed_since(started, resolve).unwrap());
        fs::write(&worker, "worker").unwrap();
        let file = fs::File::options().write(true).open(&worker).unwrap();
        file.set_times(fs::FileTimes::new().set_modified(started - Duration::from_secs(1)))
            .unwrap();
        assert!(!development_workers_changed_since(started, resolve).unwrap());
        file.set_times(fs::FileTimes::new().set_modified(started + Duration::from_secs(1)))
            .unwrap();
        assert!(development_workers_changed_since(started, resolve).unwrap());
    }
}

/// Machine endpoint discovery is always local to this launcher. In particular,
/// an SSH placement here must not recursively launch another SSH client.
pub async fn print_endpoint(existing: bool) -> Result<()> {
    mj_core::runtime::spawn_blocking(|| {
        let path = mj_core::config::config_path();
        let placement = mj_core::config::DaemonConfig::load_placement(&path)?;
        anyhow::ensure!(
            placement.runtime != mj_core::config::DaemonRuntime::Ssh,
            "{}: daemon endpoint cannot follow SSH placement; choose host, docker or podman on this machine",
            path.display()
        );
        Ok::<_, anyhow::Error>(())
    }).await.context("load endpoint placement task failed")??;
    let mut client = if existing {
        connect_existing()
            .await
            .context("no running daemon available for daemon endpoint --existing")?
    } else {
        connect_or_start().await?
    };
    let mut endpoint = client.endpoint().await?;
    endpoint.config_path = Some(mj_core::config::config_path());
    println!("{}", serde_json::to_string(&endpoint)?);
    Ok(())
}
