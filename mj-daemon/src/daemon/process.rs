use super::diagnostics::ServingPhase;
use super::*;
use mj_controller::session_manager::{GuardianStage1, GuardianStage1Verdict};
use mj_core::guardian::GuardianReviewRequest;
use mj_github_relevance::guardian_classifier::{GuardianClassifier, GuardianStage1Result};
use mj_github_watch::service::{GithubWatchHost, GithubWatchSnapshot};
use std::{future::Future, pin::Pin, time::Instant};

fn sweep_session_mirrors(
    root: &std::path::Path,
    started: SystemTime,
    sessions: &std::collections::BTreeSet<String>,
    referenced: &std::collections::BTreeSet<(String, String)>,
    cancellation: &CancellationToken,
) -> Result<bool> {
    if cancellation.is_cancelled() {
        return Ok(false);
    }
    let entries = match std::fs::read_dir(root) {
        Ok(entries) => entries,
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => return Ok(true),
        Err(error) => return Err(error.into()),
    };
    for session in entries {
        if cancellation.is_cancelled() {
            return Ok(false);
        }
        let session = session?;
        if !session.file_type()?.is_dir() {
            continue;
        }
        let Some(session_id) = session.file_name().to_str().map(str::to_owned) else {
            continue;
        };
        if !sessions.contains(&session_id) {
            if session.metadata()?.modified()? < started
                && !remove_mirror_tree(&session.path(), cancellation)?
            {
                return Ok(false);
            }
            continue;
        }
        for build in std::fs::read_dir(session.path())? {
            if cancellation.is_cancelled() {
                return Ok(false);
            }
            let build = build?;
            if !build.file_type()?.is_dir() {
                continue;
            }
            let Some(build_dir) = build.file_name().to_str().map(str::to_owned) else {
                continue;
            };
            if build_dir != mj_core::config::SESSION_MIRROR_LIVE_DIR
                && !referenced.contains(&(session_id.clone(), build_dir))
                && build.metadata()?.modified()? < started
                && !remove_mirror_tree(&build.path(), cancellation)?
            {
                return Ok(false);
            }
        }
    }
    Ok(true)
}

fn sweep_mirror_archives(
    root: &std::path::Path,
    started: SystemTime,
    cancellation: &CancellationToken,
) -> Result<bool> {
    if cancellation.is_cancelled() {
        return Ok(false);
    }
    let entries = match std::fs::read_dir(root) {
        Ok(entries) => entries,
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => return Ok(true),
        Err(error) => return Err(error.into()),
    };
    for entry in entries {
        if cancellation.is_cancelled() {
            return Ok(false);
        }
        let entry = entry?;
        if entry.file_type()?.is_dir()
            && entry.metadata()?.modified()? < started
            && !remove_mirror_tree(&entry.path(), cancellation)?
        {
            return Ok(false);
        }
    }
    Ok(true)
}

fn remove_mirror_tree(path: &std::path::Path, cancellation: &CancellationToken) -> Result<bool> {
    if cancellation.is_cancelled() {
        return Ok(false);
    }
    for entry in std::fs::read_dir(path)? {
        if cancellation.is_cancelled() {
            return Ok(false);
        }
        let entry = entry?;
        if entry.file_type()?.is_dir() {
            if !remove_mirror_tree(&entry.path(), cancellation)? {
                return Ok(false);
            }
        } else {
            std::fs::remove_file(entry.path())?;
        }
    }
    if cancellation.is_cancelled() {
        return Ok(false);
    }
    std::fs::remove_dir(path)?;
    Ok(true)
}

#[cfg(test)]
#[test]
fn session_mirror_sweep_keeps_referenced_builds() {
    let dir = tempfile::tempdir().unwrap();
    for name in ["keep", "old", mj_core::config::SESSION_MIRROR_LIVE_DIR] {
        std::fs::create_dir_all(dir.path().join("session").join(name)).unwrap();
    }
    let started = SystemTime::now() + Duration::from_secs(1);
    std::fs::create_dir_all(dir.path().join("orphan/live")).unwrap();
    let sessions = ["session".to_string()].into_iter().collect();
    let referenced = [("session".to_string(), "keep".to_string())]
        .into_iter()
        .collect();
    sweep_session_mirrors(
        dir.path(),
        started,
        &sessions,
        &referenced,
        &CancellationToken::new(),
    )
    .unwrap();
    assert!(!dir.path().join("orphan").exists());
    assert!(dir.path().join("session/keep").exists());
    assert!(!dir.path().join("session/old").exists());
    assert!(dir.path().join("session/live").exists());
}

#[tokio::test]
async fn session_mirror_sweep_stops_and_resumes_large_orphan_removal() {
    let dir = tempfile::tempdir().unwrap();
    let orphan = dir.path().join("orphan");
    std::fs::create_dir(&orphan).unwrap();
    for index in 0..20_000 {
        std::fs::write(orphan.join(format!("{index:05}")), b"mirror data").unwrap();
    }
    let started = SystemTime::now() + Duration::from_secs(1);
    let sessions = std::collections::BTreeSet::new();
    let referenced = std::collections::BTreeSet::new();
    let cancellation = CancellationToken::new();
    let sweep_cancellation = cancellation.clone();
    let root = dir.path().to_path_buf();
    let sweep = mj_core::runtime::spawn_blocking(move || {
        sweep_session_mirrors(&root, started, &sessions, &referenced, &sweep_cancellation)
    });

    tokio::time::timeout(Duration::from_secs(5), async {
        loop {
            let remaining = std::fs::read_dir(&orphan).unwrap().count();
            if remaining < 20_000 {
                cancellation.cancel();
                break;
            }
            tokio::task::yield_now().await;
        }
    })
    .await
    .expect("sweep should begin removing the orphan promptly");
    assert!(!sweep.await.unwrap().unwrap());
    assert!(orphan.exists());
    let remaining = std::fs::read_dir(&orphan).unwrap().count();
    assert!(remaining > 0, "cancellation should leave part of the tree");

    assert!(
        sweep_session_mirrors(
            dir.path(),
            started,
            &std::collections::BTreeSet::new(),
            &std::collections::BTreeSet::new(),
            &CancellationToken::new(),
        )
        .unwrap()
    );
    assert!(!orphan.exists());
}

impl GithubWatchHost for RuntimeState {
    fn github_watch_snapshot(&self) -> GithubWatchSnapshot {
        let projection = self.controller_projection();
        GithubWatchSnapshot {
            enabled: projection.config.github_events_enabled(),
            config: projection.config.github.watch,
            state: projection.state,
        }
    }

    fn github_events_enabled(&self) -> bool {
        self.with_config(Config::github_events_enabled)
    }

    async fn github_token_for_session(&self, session_id: &str) -> Result<Option<String>> {
        let controller = mj_core::runtime::spawn_blocking(Controller::load)
            .await
            .context("load controller for GitHub watch credentials")??;
        controller
            .github_token_for_session(session_id)
            .await
            .context("resolve session GitHub credential")
    }

    async fn github_token_for_repository(
        &self,
        owner: &str,
        repo: &str,
        session_id: &str,
    ) -> Result<Option<String>> {
        let controller = mj_core::runtime::spawn_blocking(Controller::load)
            .await
            .context("load controller for GitHub watch credentials")??;
        controller
            .github_token_for_repository(owner, repo, session_id)
            .await
            .context("resolve GitHub watch credential")
    }
}

struct WolfGuardianStage1(Arc<GuardianClassifier>);

impl GuardianStage1 for WolfGuardianStage1 {
    fn classify<'a>(
        &'a self,
        request: &'a GuardianReviewRequest,
    ) -> Pin<Box<dyn Future<Output = GuardianStage1Verdict> + Send + 'a>> {
        Box::pin(async move {
            match self.0.classify(request).await {
                GuardianStage1Result::Scored {
                    unsafe_prob,
                    tokens,
                    elapsed_ms,
                } => GuardianStage1Verdict::Scored {
                    unsafe_prob,
                    tokens,
                    elapsed_ms,
                },
                GuardianStage1Result::Escalated(reason) => GuardianStage1Verdict::Escalated(reason),
                GuardianStage1Result::Overflow { tokens } => {
                    GuardianStage1Verdict::Overflow { tokens }
                }
                GuardianStage1Result::Unavailable { reason } => {
                    GuardianStage1Verdict::Unavailable {
                        reason: reason.into(),
                    }
                }
            }
        })
    }
}

/// PID of the process this daemon must not outlive, if one was requested.
///
/// Tests start daemons that no client ever attaches to, so idle exit cannot
/// retire them, and a test process that dies without unwinding never runs its
/// teardown. Naming an owner makes the daemon responsible for its own lifetime.
pub(super) fn owner_pid_to_watch() -> Result<Option<u32>> {
    let Some(value) = mj_core::config::env_override("DAEMON_OWNER_PID") else {
        return Ok(None);
    };
    let pid: u32 = value
        .trim()
        .parse()
        .map_err(|_| anyhow!("MJ_DAEMON_OWNER_PID must be a process id, but it is {value:?}"))?;
    ensure!(
        process_is_alive(pid),
        "MJ_DAEMON_OWNER_PID names process {pid}, which is not running"
    );
    Ok(Some(pid))
}

/// Where this daemon runs, from [`mj_core::placement::daemon_container`].
pub(crate) fn placement() -> DaemonPlacement {
    match mj_core::placement::daemon_container() {
        Some(name) => DaemonPlacement::Container {
            name,
            runtime: match std::env::var(DAEMON_CONTAINER_RUNTIME_ENV).as_deref() {
                Ok("podman") => Some(mj_core::config::DaemonRuntime::Podman),
                Ok("docker") => Some(mj_core::config::DaemonRuntime::Docker),
                _ => None,
            },
        },
        None => DaemonPlacement::Host,
    }
}

fn api_token(override_token: Option<String>) -> Result<String> {
    match override_token {
        Some(token) if !token.is_empty() => Ok(token),
        _ => random_hex::<32>(),
    }
}

/// Parse `MJ_DAEMON_API_LISTEN` and refuse non-loopback plain HTTP outside a
/// container daemon whose host port publication binds exclusively to loopback.
fn parse_api_listen_address(
    override_value: Option<&str>,
    placement: &DaemonPlacement,
) -> Result<SocketAddr> {
    let address = match override_value {
        Some(address) => address
            .parse::<SocketAddr>()
            .with_context(|| format!("MJ_DAEMON_API_LISTEN is not an address: {address:?}"))?,
        None => return Ok(SocketAddr::new(IpAddr::V4(Ipv4Addr::LOCALHOST), 0)),
    };
    anyhow::ensure!(
        address.ip().is_loopback() || matches!(placement, DaemonPlacement::Container { .. }),
        "MJ_DAEMON_API_LISTEN must use a loopback address outside a container daemon: {address}"
    );
    Ok(address)
}

fn check_launch_admission(
    layout: &mj_core::config::DataLayout,
    launch_id: Option<&str>,
) -> Result<()> {
    let Some(id) = launch_id else {
        return Ok(());
    };
    let live = if mj_core::daemon_exit::valid_launch_id(id) {
        match std::fs::OpenOptions::new()
            .read(true)
            .write(true)
            .open(layout.daemon_launch_lock(id))
        {
            Ok(file) => match file.try_lock() {
                Ok(()) => {
                    mj_core::file_lock::FileLock::new(file).release()?;
                    false
                }
                Err(std::fs::TryLockError::WouldBlock) => true,
                Err(std::fs::TryLockError::Error(error)) => {
                    return Err(error).context("check daemon launch lock");
                }
            },
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => false,
            Err(error) => return Err(error).context("open daemon launch lock"),
        }
    } else {
        false
    };
    use mj_core::daemon_launch::{DaemonDecision, DaemonFence, daemon_at_fence};
    if live {
        return Ok(());
    }
    match daemon_at_fence(DaemonFence::LaunchEnded) {
        DaemonDecision::ExitSuperseded => Err(mj_core::daemon_exit::SupersededDaemonLaunch.into()),
        _ => unreachable!("ended launch decision"),
    }
}

fn update_daemon_launch_sidecar(
    sidecar: &std::path::Path,
    launch_id: Option<&str>,
    log_file: Option<&str>,
) -> Result<()> {
    if let Some(id) = launch_id {
        let launch = mj_core::daemon_exit::DaemonLaunch {
            pid: std::process::id(),
            launch_id: id.to_owned(),
            log_file: log_file.map(str::to_owned),
        };
        mj_core::config::atomic_write(sidecar, &serde_json::to_vec(&launch)?)
            .context("write daemon launch identity")?;
    } else {
        match std::fs::remove_file(sidecar) {
            Ok(()) => {}
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => {}
            Err(error) => return Err(error).context("remove stale daemon launch identity"),
        }
    }
    Ok(())
}

fn maintain_daemon_launch_sidecar(
    sidecar: &std::path::Path,
    launch_id: Option<&str>,
    log_file: Option<&str>,
) {
    if let Err(error) = update_daemon_launch_sidecar(sidecar, launch_id, log_file) {
        tracing::warn!(%error, path = %sidecar.display(), "could not update daemon launch identity");
    }
}

// Called while holding both the store fence and controller lock.
fn update_store_owner(layout: &mj_core::config::DataLayout, launch_id: Option<&str>) -> Result<()> {
    let path = layout.daemon_store_owner();
    if let Some(id) = launch_id {
        anyhow::ensure!(
            mj_core::daemon_exit::valid_launch_id(id),
            "invalid daemon launch ID"
        );
        mj_core::config::atomic_write(&path, id.as_bytes())?;
    } else if let Err(error) = std::fs::remove_file(&path)
        && error.kind() != std::io::ErrorKind::NotFound
    {
        return Err(error).context("clear daemon store owner");
    }
    Ok(())
}

pub async fn run_daemon_process(launch_id: Option<&str>, log_file: Option<&str>) -> Result<()> {
    if let Some(worker) = mj_core::daemon_ancestry::worker_ancestor(std::process::id()) {
        tracing::warn!(worker_root = %worker.root.display(), "{}", mj_core::daemon_ancestry::warning(&worker));
    }
    // Checked before the store is locked so a bad value fails fast and leaves
    // no daemon state behind.
    let owner_pid = owner_pid_to_watch()?;
    let cancellation = mj_controller::termination::Coordinator::install().token();
    let opening = Instant::now();
    let layout = mj_core::config::DataLayout::current();
    mj_core::config::create_owner_only_directory(layout.root())?;
    let fence = mj_core::file_lock::FileLock::acquire_blocking(&layout.daemon_store_fence_lock())
        .context("acquire daemon store fence")?;
    check_launch_admission(&layout, launch_id)?;
    let guard = match ControllerStoreGuard::acquire() {
        Ok(guard) => guard,
        Err(error) if error.is::<mj_controller::controller::StoreAlreadyOwnedError>() => {
            match mj_core::daemon_launch::daemon_at_fence(
                mj_core::daemon_launch::DaemonFence::StoreBusy,
            ) {
                mj_core::daemon_launch::DaemonDecision::ExitStoreOwned => return Err(error),
                _ => unreachable!("store-busy decision"),
            }
        }
        Err(error) => return Err(error),
    };
    // Reopen by path: unlinking admission while the store was being acquired
    // must supersede this launch before it can serve.
    if let Err(error) = check_launch_admission(&layout, launch_id) {
        drop(guard);
        drop(fence);
        return Err(error);
    }
    match mj_core::daemon_launch::daemon_at_fence(mj_core::daemon_launch::DaemonFence::Admitted) {
        mj_core::daemon_launch::DaemonDecision::Start => {}
        _ => unreachable!("admitted launch decision"),
    }
    update_store_owner(&layout, launch_id)?;
    drop(fence);
    let sidecar = mj_core::config::DataLayout::current().daemon_launch_sidecar();
    let previous_launch = match std::fs::read(&sidecar) {
        Ok(bytes) => match serde_json::from_slice::<mj_core::daemon_exit::DaemonLaunch>(&bytes) {
            Ok(launch) => Some(launch),
            Err(error) => {
                tracing::warn!(%error, "could not read previous daemon launch identity");
                None
            }
        },
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => None,
        Err(error) => {
            tracing::warn!(%error, "could not read previous daemon launch identity");
            None
        }
    };
    // Preserve the predecessor's identity until its crash has been reported.
    super::previous_daemon::report_unclean_previous_daemon(previous_launch.as_ref());
    maintain_daemon_launch_sidecar(&sidecar, launch_id, log_file);
    let database_writer = guard.start_database_writer()?;
    log_startup_phase("open the store", opening);
    let epilogue_started = AtomicBool::new(false);
    let mut outcome = run_daemon_runtime(
        &epilogue_started,
        owner_pid,
        cancellation.clone(),
        launch_id,
    )
    .await;
    cancellation.cancel();
    if !epilogue_started.load(Ordering::Acquire) {
        // Initialization failed before the runtime-owned epilogue existed.
        // The same process-level bound still applies to closing the writer.
        spawn_shutdown_watchdog(None);
    }
    // The writer commits every write it accepted before it stops, so this is
    // the one wait after the epilogue that durability requires. Timed, so a
    // slow exit says whether the writer or the runtime held it.
    let writer_started = Instant::now();
    let writer_shutdown = mj_core::runtime::spawn_blocking(move || database_writer.shutdown())
        .await
        .context("database writer shutdown task panicked")
        .and_then(std::convert::identity);
    let writer_took = writer_started.elapsed();
    if writer_took >= Duration::from_millis(250) {
        tracing::info!(
            duration_ms = writer_took.as_millis(),
            "database writer shut down"
        );
    }
    record_daemon_cleanup(&mut outcome, "shut down database writer", writer_shutdown);
    if outcome.is_ok() && launch_id.is_some() {
        let sidecar = mj_core::config::DataLayout::current().daemon_launch_sidecar();
        maintain_daemon_launch_sidecar(&sidecar, None, None);
    }
    outcome
}

pub(super) async fn run_daemon_runtime(
    epilogue_started: &AtomicBool,
    owner_pid: Option<u32>,
    cancellation: CancellationToken,
    launch_id: Option<&str>,
) -> Result<()> {
    let uploads = mj_core::config::DataLayout::current().uploads_dir();
    if tokio::fs::try_exists(&uploads).await? {
        tokio::fs::remove_dir_all(&uploads).await?;
    }
    let progress = super::diagnostics::DaemonProgressMonitor::start()?;
    let startup_began = Instant::now();
    // Before this daemon can start a checkpoint, so every checkpoint file older
    // than this belongs to a checkpoint that no longer runs.
    let started = SystemTime::now();
    let startup_work = mj_controller::upgrade::startup_recovery()?;
    // Freeze worker sources before any session can be created or upgraded.
    // Copying binaries belongs on a blocking task, never the runtime event loop.
    mj_core::runtime::spawn_blocking(mj_controller::controller::pin_worker_binary_sources)
        .await
        .context("worker source snapshot task failed")??;
    // Lock files outlive the SSH masters they guarded (launch finding R3-11).
    mj_core::runtime::spawn_blocking(
        mj_controller::targets::SshSessions::remove_stale_master_locks,
    )
    .await
    .context("SSH master lock cleanup task failed")?;
    Controller::recover_config_id_rename()?;
    let config = Config::load()?;
    // Records written before secret references were stored as references hold
    // the resolved values. Rewrite them before anything reads or serves them.
    mj_controller::database::scrub_resolved_target_secrets(&config)
        .context("remove resolved secrets from recorded target settings")?;
    mj_controller::database::recover_interrupted_checkpointing_sessions(
        &chrono::Utc::now().to_rfc3339_opts(chrono::SecondsFormat::Secs, true),
    )?;
    mj_controller::controller::reconcile_managed_checkpoint_archives()?;

    let loading = Instant::now();
    let (controller, retired_ids) = mj_core::runtime::spawn_blocking(|| {
        use mj_controller::database::{EnvironmentPhase, load_retired_harness_sessions};
        let mut controller = Controller::load()?;
        controller.prepare_persisted_sessions()?;
        let retired = load_retired_harness_sessions()?;
        let outstanding = retired.iter()
            .filter(|session| session.owned_environment.as_ref().is_some_and(|environment|
                environment.phase != EnvironmentPhase::Reclaimed))
            .map(|session| format!("{} ({})", session.session_id, session.harness_kind))
            .collect::<Vec<_>>();
        if !outstanding.is_empty() {
            tracing::warn!(
                count = outstanding.len(),
                sessions = %outstanding.join(", "),
                "retired-harness sessions still own environments; run `mj doctor` for details or `mj destroy --session <id>` to remove one"
            );
        }
        let retired_ids = retired.into_iter().map(|session| session.session_id).collect::<BTreeSet<_>>();
        Ok::<_, anyhow::Error>((controller, retired_ids))
    })
    .await
    .context("prepare persisted daemon sessions")??;
    let startup_config = controller.config.clone();
    if let Err(error) = mj_core::runtime::spawn_blocking(move || {
        super::snapshot::sync_role_assignments(&startup_config)
    })
    .await
    {
        tracing::warn!(%error, "role assignment sync task failed");
    }
    log_startup_phase("load persisted sessions", loading);
    // A local session an earlier release started from a profile home keeps
    // running from it until it is next staged. The link has to be in place
    // before any launch configuration is refreshed or any credential sync runs.
    {
        let state = controller.state.clone();
        mj_core::runtime::spawn_blocking(move || {
            mj_controller::controller::local_profile_homes::link_profile_homes_of_earlier_sessions(
                &state,
            )
        })
        .await
        .context("earlier sessions' profile home link task failed")?;
    }
    // A container launcher chooses the endpoint and token, because it
    // publishes the port and writes `daemon.json` itself; otherwise the daemon
    // picks both.
    let listen = match mj_core::config::env_override("DAEMON_LISTEN") {
        Some(address) => address
            .parse::<SocketAddr>()
            .with_context(|| format!("MJ_DAEMON_LISTEN is not an address: {address:?}"))?,
        None => SocketAddr::new(IpAddr::V4(Ipv4Addr::LOCALHOST), 0),
    };
    let listener = TcpListener::bind(listen)
        .await
        .with_context(|| format!("bind the Mjolnir daemon endpoint {listen}"))?;
    let token = match mj_core::config::env_override("DAEMON_TOKEN") {
        Some(token) if !token.is_empty() => token,
        _ => random_hex::<32>()?,
    };
    let metadata = DaemonMetadata {
        protocol_version: PROTOCOL_VERSION,
        pid: std::process::id(),
        address: listener.local_addr()?,
        token,
        started_at: chrono::Utc::now().to_rfc3339_opts(chrono::SecondsFormat::Secs, true),
        // The version, with the revision and build times as semver build
        // metadata that older clients ignore; see `mj_client::build_identity`.
        build_version: mj_client::build_identity::this_build().published(),
        // This is the daemon's own answer to "which start are you": a fresh
        // random value every time the process starts, so a client can tell a
        // replacement from the daemon it was talking to without a PID.
        instance_id: random_hex::<16>()?,
        // Keeping this answer in the daemon means clients no longer read
        // `/proc`.
        placement: placement(),
    };
    let workspaces = mj_core::runtime::spawn_blocking(mj_controller::database::list_workspaces)
        .await
        .context("daemon workspace load task panicked")??;
    let materialized_seed = mj_core::runtime::spawn_blocking(super::owner::load_materialized_seed)
        .await
        .context("daemon materialized session seed task panicked")??;
    // Start the primary manager after store preparation. Bootstrap failures
    // below have an awaited epilogue just like failures in the serving loop.
    let (delegation_tx, delegation_updates) = mj_controller::session_manager::delegation_channel();
    let manager =
        mj_controller::session_manager::spawn_session_manager_observed(Some(delegation_tx))?;
    manager
        .control
        .update_model_policies(&controller.config, &controller.state);
    let manager_targets = manager.targets;
    let manager_updates = manager.updates;
    let manager_control = manager.control.clone();
    let manager_shutdown = manager.shutdown;
    let session_gate = manager_control.session_gate.clone();
    // Worker upgrades share admission with foreground lifecycle operations.
    let mut worker_upgrades = crate::worker_upgrade::WorkerUpgradeCoordinator::spawn(
        manager_control.clone(),
        &session_gate,
    );
    let mut state = RuntimeState::new(
        manager_control.clone(),
        Controller {
            config: controller.config.clone(),
            state: controller.state.clone(),
        },
        session_gate.clone(),
        worker_upgrades.observer(),
        workspaces,
    );
    state.launch_id = launch_id.map(str::to_owned);
    let state = Arc::new(state);
    state.owner().seed_materialized(materialized_seed);
    let sync_runtime = Arc::downgrade(&state);
    manager_control.install_sync_repository_provider(Arc::new(move |id, repositories| {
        let runtime = sync_runtime
            .upgrade()
            .context("daemon stopped before repository resolution")?;
        let controller = {
            let owner = runtime.owner();
            let source = owner.controller();
            Controller {
                config: source.config.clone(),
                state: source.state.clone(),
            }
        };
        controller.live_sync_inputs(id, &mj_core::targets::ProcessExecutor, repositories)
    }));
    let failure_runtime = Arc::downgrade(&state);
    manager_control.install_harness_failure_handler(Arc::new(move |id, failure| {
        let runtime = failure_runtime.clone();
        Box::pin(async move {
            let runtime = runtime
                .upgrade()
                .context("daemon stopped before readiness failure could be applied")?;
            runtime.fail_unready_session(id, failure).await
        })
    }));
    let guardian_classifier = Arc::new(GuardianClassifier::new(
        mj_core::config::DataLayout::current().root().to_path_buf(),
        controller.config.guardian.use_gpu,
        controller.config.guardian.gpu_device,
    ));
    manager_control.install_guardian_stats_recorder(Arc::new(|record| {
        mj_core::runtime::spawn_blocking(move || {
            if let Err(error) = mj_controller::database::record_guardian_review(&record) {
                tracing::warn!(%error, "could not record Guardian review");
            }
        });
    }));
    manager_control
        .install_guardian_stage1(Arc::new(WolfGuardianStage1(guardian_classifier.clone())));
    state
        .reviewer_runtime
        .set(Arc::downgrade(&state))
        .expect("reviewer runtime installed once");
    // Fires once the startup start of Apple's container service has finished,
    // however it ended, so the image refresher's first look sees the service
    // as startup left it instead of mid-start.
    let apple_container_settled = CancellationToken::new();
    let apple_container_startup = spawn_apple_container_startup(
        state.clone(),
        cancellation.clone(),
        apple_container_settled.clone(),
        config.targets.values().any(|target| {
            matches!(
                target,
                mj_core::config::TargetTemplate::AppleContainer { .. }
            )
        }),
    );
    // Bootstrap already owns live managers. Capture its error so those owners
    // are shut down before the process-level writer can be closed.
    let bootstrapping = Instant::now();
    let bootstrap = async {
        let (mut move_operations, close_operations) =
            blocking(mj_controller::database::load_move_recovery).await?;
        move_operations.retain(|op| !retired_ids.contains(&op.selection.session_id));
        let moves = move_operations.len();
        let move_sessions = move_operations
            .iter()
            .map(|operation| operation.selection.session_id.clone())
            .collect::<BTreeSet<_>>();
        let move_owners = state
            .recover_moves(move_operations, &close_operations, &retired_ids)
            .await?;
        let mut lifecycle_owned = move_owners.moves;
        let mut restart_intents = blocking(mj_controller::database::load_session_restarts).await?;
        restart_intents.retain(|intent| !retired_ids.contains(&intent.session_id));
        let restarts = restart_intents.len();
        lifecycle_owned.extend(
            restart_intents
                .iter()
                .map(|intent| intent.session_id.clone()),
        );
        lifecycle_owned.extend(state.recover_restarts(restart_intents).await?);
        let mut create_intents =
            blocking(mj_controller::database::load_session_create_intents).await?;
        create_intents.retain(|intent| !retired_ids.contains(&intent.session_id));
        let creates = create_intents.len();
        lifecycle_owned.extend(state.recover_creates(create_intents).await?);
        let (retained_cleanups, startup_cleanups) = {
            let owner = state.owner();
            let sessions = &owner.controller().state.sessions;
            (
                sessions
                    .values()
                    .filter(|session| {
                        session.state == mj_core::state::SessionState::Stopped
                            && session.target.is_some()
                    })
                    .count(),
                sessions
                    .values()
                    .filter(|session| session.state == mj_core::state::SessionState::StartupCleanup)
                    .count(),
            )
        };
        state.resume_retained_cleanups().await;
        state.resume_startup_cleanups(true).await;
        tracing::info!(
            moves,
            restarts,
            creates,
            retained_cleanups,
            startup_cleanups,
            "daemon startup: recovery of moves, restarts and cleanups queued"
        );
        state.restore_startup_deliveries(&cancellation).await?;
        super::notices::restore_pending_session_notices(std::sync::Arc::clone(&state)).await?;
        Ok::<_, anyhow::Error>((move_sessions, lifecycle_owned, move_owners.closes))
    }
    .await;
    log_startup_phase("recover moves and startup deliveries", bootstrapping);
    let (move_sessions, move_owned, move_closes) = match bootstrap {
        Ok(ownership) => ownership,
        Err(error) => {
            epilogue_started.store(true, Ordering::Release);
            spawn_shutdown_watchdog(None);
            cancellation.cancel();
            let mut outcome = Err(error);
            if let Some(apple_container_startup) = apple_container_startup {
                record_daemon_cleanup(
                    &mut outcome,
                    "join Apple container startup after bootstrap failure",
                    apple_container_startup.await.map_err(anyhow::Error::new),
                );
            }
            record_daemon_cleanup(
                &mut outcome,
                "shut down bootstrap worker upgrade coordinator",
                worker_upgrades.shutdown().await,
            );
            record_daemon_cleanup(
                &mut outcome,
                "shut down code review host after bootstrap failure",
                state
                    .review_host()
                    .shutdown()
                    .await
                    .map_err(anyhow::Error::msg),
            );
            record_daemon_cleanup(
                &mut outcome,
                "cancel bootstrap lifecycle operations",
                state.cancel_and_wait_lifecycles().await,
            );
            record_daemon_cleanup(
                &mut outcome,
                "drain bootstrap startup deliveries",
                state.cancel_and_join_startup_prompts().await,
            );
            record_daemon_cleanup(
                &mut outcome,
                "shut down bootstrap session manager",
                manager_shutdown.shutdown().await,
            );
            return outcome;
        }
    };
    // Checkpoint files that a cancelled or interrupted checkpoint left in a
    // local worker root. Deleting them can take minutes after a long leak, so
    // this runs beside the daemon rather than before it serves. It stops at
    // shutdown, and the next start finishes it.
    let checkpoint_sweep = {
        let cancellation = cancellation.clone();
        mj_core::runtime::spawn_blocking(move || {
            mj_controller::controller::sweep_local_checkpoint_leftovers(
                &mj_controller::targets::BoundedProcessExecutor::new(Duration::from_secs(15)),
                started,
                &|| cancellation.is_cancelled(),
            );
        })
    };
    let mirror_sweep_cancellation = cancellation.child_token();
    let sweep_cancellation = mirror_sweep_cancellation.clone();
    let mirror_sweep = mj_core::runtime::spawn_blocking(move || {
        let result = (|| -> Result<bool> {
            let snapshot = mj_controller::database::session_mirror_sweep_snapshot()?;
            let layout = mj_core::config::DataLayout::current();
            let path = layout.session_mirror_build_dir("", "");
            if !sweep_session_mirrors(
                &path,
                started,
                &snapshot.sessions,
                &snapshot.builds,
                &sweep_cancellation,
            )? {
                return Ok(false);
            }
            sweep_mirror_archives(
                &layout.mirror_archive_temp_dir(),
                started,
                &sweep_cancellation,
            )
        })();
        match result {
            Ok(false) => {
                tracing::debug!("session mirror sweep cancelled; it will resume next start")
            }
            Ok(true) => {}
            Err(error) => {
                tracing::warn!(error = %format!("{error:#}"), "session mirror sweep failed");
            }
        }
    });
    // Host snapshot cache 48-hour expiry sweep and timer. Holds no daemon
    // handoff admission; stops on cancellation and rebuilds from SQLite rows
    // at the next daemon startup.
    let host_snapshot_cache_expiry = {
        let cancellation = cancellation.clone();
        mj_core::runtime::spawn(async move {
            let wakeup = mj_controller::controller::host_snapshot_cache_wakeup();
            let ttl = chrono::Duration::seconds(
                mj_controller::controller::HOST_SNAPSHOT_CACHE_TTL.as_secs() as i64,
            );
            loop {
                if cancellation.is_cancelled() {
                    return;
                }
                let sweep_cancel = cancellation.clone();
                let _ = mj_core::runtime::spawn_blocking(move || {
                    mj_controller::controller::sweep_expired_host_snapshot_cache(
                        &mj_controller::targets::BoundedProcessExecutor::new(Duration::from_secs(
                            15,
                        )),
                        chrono::Utc::now(),
                        &|| sweep_cancel.is_cancelled(),
                    );
                })
                .await;
                if cancellation.is_cancelled() {
                    return;
                }
                let sleep_for = match mj_core::runtime::spawn_blocking(
                    mj_controller::database::earliest_host_snapshot_cache_written_at,
                )
                .await
                {
                    Ok(Ok(Some(ts))) => match chrono::DateTime::parse_from_rfc3339(&ts) {
                        Ok(dt) => {
                            let due = dt.with_timezone(&chrono::Utc) + ttl;
                            let remaining = due - chrono::Utc::now();
                            if remaining <= chrono::Duration::zero() {
                                // Overdue row remained (e.g. unreachable host); retry after backoff.
                                Some(Duration::from_secs(900))
                            } else {
                                Some(
                                    remaining
                                        .to_std()
                                        .unwrap_or_else(|_| Duration::from_secs(900)),
                                )
                            }
                        }
                        Err(error) => {
                            tracing::warn!(
                                ts,
                                %error,
                                "invalid host_snapshot_cache written_at timestamp; retrying expiry sweep after backoff"
                            );
                            Some(Duration::from_secs(900))
                        }
                    },
                    Ok(Ok(None)) => None,
                    Ok(Err(error)) => {
                        tracing::warn!(
                            error = %format!("{error:#}"),
                            "host_snapshot_cache expiry query failed; retrying after backoff"
                        );
                        Some(Duration::from_secs(900))
                    }
                    Err(error) => {
                        tracing::warn!(
                            %error,
                            "host_snapshot_cache expiry query task failed; retrying after backoff"
                        );
                        Some(Duration::from_secs(900))
                    }
                };
                match sleep_for {
                    Some(delay) => {
                        tokio::select! {
                            _ = cancellation.cancelled() => return,
                            _ = wakeup.notified() => {}
                            _ = tokio::time::sleep(delay) => {}
                        }
                    }
                    None => {
                        tokio::select! {
                            _ = cancellation.cancelled() => return,
                            _ = wakeup.notified() => {}
                        }
                    }
                }
            }
        })
    };
    let activity_cleanup = {
        let cancellation = cancellation.clone();
        mj_core::runtime::spawn(async move {
            if let Err(error) = super::activity_cleanup::run(cancellation).await {
                tracing::warn!(error = %format!("{error:#}"), "API activity cleanup stopped; the next daemon will retry");
            }
        })
    };
    let (delegation_services, mut delegation_task) = super::delegation::spawn(
        state.clone(),
        manager_control.clone(),
        delegation_updates,
        cancellation.clone(),
    );
    let listen = parse_api_listen_address(
        mj_core::config::env_override("DAEMON_API_LISTEN").as_deref(),
        &metadata.placement,
    )?;
    let api_listener = TcpListener::bind(listen)
        .await
        .with_context(|| format!("bind the Mjolnir HTTP API endpoint {listen}"))?;
    let api_endpoint = ApiEndpointMetadata {
        address: api_listener.local_addr()?,
        token: api_token(mj_core::config::env_override("DAEMON_API_TOKEN"))?,
        pid: metadata.pid,
        instance_id: metadata.instance_id.clone(),
        protocol_version: metadata.protocol_version,
    };
    let (api_options, mut api_task) = crate::server_runtime::start_api(
        api_listener,
        api_endpoint.token.clone(),
        cancellation.clone(),
        manager_control.clone(),
        state.clone(),
        delegation_services,
    )
    .await?;
    let mut api_outcome = None;
    // Reviewer prewarm holds no admission: it is cancelled with the daemon
    // and planned again from the session records by the next one.
    let reviewer_prewarm = super::prewarm::spawn(state.clone(), cancellation.clone());
    // Recovery can inspect the initial turn immediately. Install the quota
    // owner and its current profile identities before starting that reader.
    let mut update_feed = continuation::spawn(state.clone(), manager_updates, cancellation.clone());

    // CPU publication is bounded and reconstructed from workers. It holds no
    // admission during handoff and exits with the daemon's cancellation token.
    let cpu_publication = {
        let mut receiver = manager.session_cpu;
        let state = state.clone();
        let cancellation = cancellation.clone();
        mj_core::runtime::spawn(async move {
            let mut next_publication = tokio::time::Instant::now();
            loop {
                tokio::select! {
                    _ = cancellation.cancelled() => return,
                    changed = receiver.changed() => {
                        if changed.is_err() {
                            tracing::error!("session CPU publication channel closed");
                            return;
                        }
                    }
                }
                // Publish the first update promptly, then coalesce other actors'
                // updates. A separate polling phase adds a needless ten seconds.
                tokio::select! {
                    _ = cancellation.cancelled() => return,
                    _ = tokio::time::sleep_until(next_publication) => {}
                }
                receiver.borrow_and_update();
                state.publish_revision();
                next_publication = tokio::time::Instant::now() + Duration::from_secs(10);
            }
        })
    };
    let project_catalog = mj_core::runtime::spawn(state.projects().run(cancellation.child_token()));
    // Before the web viewer starts: it shows this service's readings.
    let capacity_service =
        super::capacity::spawn_capacity_service(state.clone(), cancellation.clone());
    let mut availability = mj_core::runtime::spawn(super::availability::run(
        state.clone(),
        cancellation.clone(),
    ));
    let mut availability_outcome = None;
    let notification_pruning = mj_core::runtime::spawn(super::attention::prune_read_notifications(
        state.clone(),
        cancellation.clone(),
    ));

    let jev_notice_state = state.clone();
    let jev_notice_cancel = cancellation.clone();
    let jev_notices = mj_core::runtime::spawn(async move {
        super::jev_limit::publish_notices(&jev_notice_state, jev_notice_cancel).await
    });

    // The first publication uses the same owner-filtered inputs as every
    // refresh, after bootstrap re-admits interrupted lifecycle work.
    let target_refresh = spawn_manager_target_refresher(
        manager_targets.clone(),
        cancellation.clone(),
        state.clone(),
    );
    let compatibility_watch = spawn_store_compatibility_watch(cancellation.clone());
    // Holds no admission: handoff cancels it (see the spawn's own comment).
    #[cfg(unix)]
    let quota_harness_prewarm = crate::pollers::spawn_quota_harness_prewarm(
        state.with_config(crate::pollers::enabled_quota_profiles),
        cancellation.clone(),
    );
    let image_refresh = spawn_image_refresher(
        {
            let state = state.clone();
            move || state.with_config(Clone::clone)
        },
        {
            // A background download is the daemon's own work, not a session's,
            // so these notices carry an empty session id and reach every
            // workspace.
            let state = state.clone();
            move |report| {
                let text = match report {
                    crate::pollers::ImageRefreshReport::Started { host, image } => {
                        format!("Downloading image {image} for {host}\u{2026}")
                    }
                    crate::pollers::ImageRefreshReport::Pulled { host, image } => {
                        format!("Image {image} is ready on {host}.")
                    }
                    crate::pollers::ImageRefreshReport::Failed { host, image, error } => {
                        format!("Could not pull image {image} on {host}: {error}")
                    }
                };
                state.push_notice("", text);
            }
        },
        apple_container_settled,
        cancellation.clone(),
    );
    let exit_when_idle = mj_core::config::env_override_os("DAEMON_EXIT_WHEN_IDLE").is_some();
    let mut idle_tick = tokio::time::interval(Duration::from_millis(100));
    idle_tick.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
    let mut owner_tick = tokio::time::interval(Duration::from_millis(500));
    owner_tick.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
    let mut recovery_tick = tokio::time::interval(Duration::from_millis(250));
    recovery_tick.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
    let mut background_policy_tick = tokio::time::interval(Duration::from_secs(1));
    background_policy_tick.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
    // How often the harness readiness wait is looked at. The wait itself is
    // minutes long, so this only bounds how late a failure is noticed, and it
    // reads in-memory state rather than the store.
    let mut progress_tick = tokio::time::interval(Duration::from_secs(1));
    progress_tick.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
    let (interrupted_close_tx, mut interrupted_close_rx) = tokio::sync::mpsc::unbounded_channel();
    let mut interrupted_close_tasks = Vec::new();
    for session_id in interrupted_suspend_session_ids(&controller)
        .into_iter()
        .chain(move_closes)
        .collect::<BTreeSet<_>>()
    {
        if move_owned.contains(&session_id) {
            continue;
        }
        let recovery_state = state.clone();
        let recovery_shutdown = cancellation.clone();
        let updates = interrupted_close_tx.clone();
        // A child's durable close is resumed by every daemon. Its worker
        // connection may be unavailable for minutes and must not hold startup
        // admission after the daemon begins serving.
        // An accepted origin-delta suspend waits on its worker, which owns the
        // durable stop request; the next daemon resumes that wait.
        let upgrade_work = (!controller.state.subagents.contains_key(&session_id)
            && !controller.suspend_wait_is_worker_owned(&session_id))
        .then(|| startup_work.clone());
        let interrupted_close_task = mj_core::runtime::spawn(async move {
            let _upgrade_work = upgrade_work;
            let result = tokio::select! {
                result = recovery_state.recover_suspension(session_id.clone()) => result,
                () = recovery_shutdown.cancelled() => return,
            }
            .map(|()| crate::pollers::LifecycleSuccess::Closed)
            .map_err(|error| format!("{error:#}"));
            if updates
                .send(crate::pollers::LifecycleUpdate {
                    session_id,
                    result,
                    deferred_cleanup: false,
                })
                .is_err()
            {
                tracing::debug!("suspension recovery receiver stopped");
            }
        });
        interrupted_close_tasks.push(interrupted_close_task);
    }
    let interrupted_closes = interrupted_close_tasks.len();
    // A destroy that failed left its record in `Error` with the target still
    // present; it is finished the way `mj destroy` finishes it. The branch is
    // kept, because whether to delete it was that command's choice and is not
    // recorded.
    for session_id in interrupted_destroy_session_ids(&controller) {
        let recovery_state = state.clone();
        let recovery_shutdown = cancellation.clone();
        let updates = interrupted_close_tx.clone();
        let upgrade_work = startup_work.clone();
        interrupted_close_tasks.push(mj_core::runtime::spawn(async move {
            let _upgrade_work = upgrade_work;
            let result = tokio::select! {
                result = recovery_state.recover_destruction(session_id.clone()) => result,
                () = recovery_shutdown.cancelled() => return,
            }
            .map(|()| crate::pollers::LifecycleSuccess::ForceDestroyed)
            .map_err(|error| format!("{error:#}"));
            let _ = updates.send(crate::pollers::LifecycleUpdate {
                session_id,
                result,
                deferred_cleanup: false,
            });
        }));
    }
    let interrupted_destroys = interrupted_close_tasks.len() - interrupted_closes;
    tracing::info!(
        interrupted_closes,
        interrupted_destroys,
        "daemon startup: interrupted closes and destroys resumed"
    );
    // Whatever is still in an in-flight lifecycle state now has no owner: the
    // moves, the interrupted closes, and the checkpointing rows above are
    // every operation that legitimately resumes. The list comes from the
    // startup snapshot, so a session created after this cannot be caught by
    // it, and the writes run off this path because they touch the database.
    let reconciliation = {
        let unowned = unowned_interrupted_lifecycles(
            &controller,
            &move_owned.union(&move_sessions).cloned().collect(),
        );
        tracing::info!(
            sessions = unowned.len(),
            "daemon startup: interrupted lifecycles to mark failed"
        );
        (!unowned.is_empty()).then(|| {
            let state = state.clone();
            let upgrade_work = startup_work.clone();
            mj_core::runtime::spawn(async move {
                let _upgrade_work = upgrade_work;
                let reconciled = mj_core::runtime::spawn_blocking(move || {
                    let mut controller = Controller::load()?;
                    let mut reconciled = 0usize;
                    for (session_id, cause) in unowned {
                        match controller.fail_interrupted_lifecycle(&session_id, &cause) {
                            Ok(true) => {
                                tracing::warn!(%session_id, %cause, "session left in flight by a daemon restart marked failed");
                                reconciled += 1;
                            }
                            Ok(false) => {}
                            Err(error) => tracing::warn!(
                                %session_id,
                                error = format!("{error:#}"),
                                "could not reconcile an interrupted lifecycle state"
                            ),
                        }
                    }
                    anyhow::Ok(reconciled)
                })
                .await;
                match reconciled {
                    Ok(Ok(0)) => {}
                    Ok(Ok(_)) => refresh_runtime_controller(&state).await,
                    Ok(Err(error)) => tracing::warn!(
                        error = format!("{error:#}"),
                        "could not load the controller to reconcile interrupted lifecycles"
                    ),
                    Err(error) => {
                        tracing::warn!(%error, "interrupted lifecycle reconciliation task failed");
                    }
                }
            })
        })
    };
    // Rows left as tombstones by an older build, or by a discard that could
    // not finish before the daemon stopped. The list comes from the startup
    // snapshot, so a session that becomes lost after this is handled by the
    // view watcher instead.
    let tombstone_sweep = {
        let tombstones = tombstone_session_ids(&controller);
        tracing::info!(
            sessions = tombstones.len(),
            "daemon startup: tombstones to discard"
        );
        (!tombstones.is_empty()).then(|| {
            let state = state.clone();
            let upgrade_work = startup_work.clone();
            mj_core::runtime::spawn(async move {
                let _upgrade_work = upgrade_work;
                for session_id in tombstones {
                    state.discard_lost_session(session_id).await;
                }
            })
        })
    };
    let phone_task = if config.phone.enabled {
        Some(spawn_phone_server(
            config.phone,
            cancellation.clone(),
            state.clone(),
            api_options,
        ))
    } else {
        drop(api_options);
        state.set_phone_status(WebViewerStatus::Disabled);
        state.web_viewer.publish(crate::server::WebViewerAccess::Unavailable("Web access is disabled. Enable [phone].enabled in your configuration, then restart the daemon.".into()));
        None
    };
    let daemon_metadata_path = metadata_path();
    let mut client_tasks = tokio::task::JoinSet::new();
    let mut delegation_outcome = None;
    let mut mailbox_task = mj_core::runtime::spawn(crate::daemon::mailbox_delivery::run(
        state.clone(),
        manager_control.clone(),
        cancellation.clone(),
    ));
    let mut github_watch_task = mj_core::runtime::spawn(mj_github_watch::service::run(
        state.clone(),
        cancellation.clone(),
    ));

    let mut alert_task = mj_core::runtime::spawn(crate::daemon::push_delivery::run_alerts(
        state.clone(),
        cancellation.clone(),
    ));
    let mut alert_outcome = None;
    let mut mailbox_outcome = None;
    let mut github_watch_outcome = None;

    // Everything a client can use is initialized before this atomic
    // publication. From here on every exit, including an error from the test
    // hook or the event loop, flows through the same bounded epilogue.
    let tool_detail_backfill = mj_core::runtime::spawn(backfill_tool_details(cancellation.clone()));
    let turn_selection_backfill =
        mj_core::runtime::spawn(reconcile_turn_selections(cancellation.clone()));
    let mut auto_afk = auto_afk::spawn(state.clone(), cancellation.clone());
    let mut auto_afk_outcome = None;
    let mut outcome = async {
        write_api_endpoint(&api_endpoint)?;
        write_metadata(&daemon_metadata_path, &metadata)?;
        reach_test_hook("daemon_metadata_before_listening").await?;
        tracing::info!(
            elapsed_ms = startup_began.elapsed().as_millis(),
            resumed_close_and_destroy_tasks = interrupted_close_tasks.len(),
            "daemon startup recovery finished"
        );
        tracing::info!("the daemon is serving");
        drop(startup_work);
        loop {
            progress.serving_tick();
            tokio::select! {
                _ = cancellation.cancelled() => break,
                _ = progress_tick.tick() => {},
                result = supervise_service(&mut api_task, &mut api_outcome, &cancellation, "loopback HTTP API") => {
                    result?;
                    break;
                }
                result = supervise_service(&mut auto_afk, &mut auto_afk_outcome, &cancellation, "auto AFK service") => {
                    result?;
                    break;
                }
                result = supervise_service(&mut alert_task, &mut alert_outcome, &cancellation, "notification service") => {
                    result?;
                    break;
                }
                result = supervise_service(&mut availability, &mut availability_outcome, &cancellation, "availability service") => {
                    result?;
                    break;
                }
                result = supervise_service(&mut mailbox_task, &mut mailbox_outcome, &cancellation, "mailbox outbox service") => {
                    result?;
                    break;
                }
                result = supervise_service(&mut github_watch_task, &mut github_watch_outcome, &cancellation, "GitHub watch service") => {
                    result?;
                    break;
                }
                result = supervise_service(&mut delegation_task, &mut delegation_outcome, &cancellation, "delegation coordinator") => {
                    result?;
                    break;
                }
                _ = idle_tick.tick(), if exit_when_idle && state.ever_attached.load(Ordering::Acquire) => {
                    progress.phase(ServingPhase::IdleCheck);
                    state.prune_dead_clients();
                    if state.attachments().is_empty() {
                        break;
                    }
                }
                _ = owner_tick.tick(), if owner_pid.is_some() => {
                    progress.phase(ServingPhase::OwnerCheck);
                    if let Some(owner) = owner_pid
                        && !process_is_alive(owner)
                    {
                        tracing::info!(owner_pid = owner, "daemon owner process exited; shutting down");
                        break;
                    }
                }
                _ = recovery_tick.tick() => {
                    progress.phase(ServingPhase::Recovery);
                    publish_background_results(
                        &state,
                        std::iter::from_fn(|| worker_upgrades.try_result()),
                    );
                }
                _ = background_policy_tick.tick() => {
                    progress.phase(ServingPhase::BackgroundPolicy);
                    state.refresh_background_policies();
                    state.resume_startup_cleanups(false).await;
                }
                completed = interrupted_close_rx.recv() => {
                    progress.phase(ServingPhase::SuspensionRecovery);
                    if let Some(completed) = completed {
                        let recovered = completed.result.is_ok();
                        if let Err(error) = completed.result {
                            tracing::warn!(session_id = %completed.session_id, %error, "daemon could not resume interrupted close");
                        }
                        refresh_runtime_controller(&state).await;
                        if recovered && completed.deferred_cleanup
                            && let Err(error) = state.start_deferred_cleanup(completed.session_id.clone()).await
                        {
                            tracing::warn!(session_id = %completed.session_id, error = format!("{error:#}"), "could not continue cleanup after interrupted close");
                            state.push_notice(
                                &completed.session_id,
                                format!("Could not continue container storage cleanup: {error:#}"),
                            );
                        }
                    }
                }
                accepted = listener.accept() => {
                    progress.phase(ServingPhase::Client);
                    let (stream, peer) = accepted.context("accept Mjolnir daemon client")?;
                    if !peer.ip().is_loopback() {
                        tracing::warn!(%peer, "rejected non-loopback daemon client");
                        continue;
                    }
                    let metadata = metadata.clone();
                    let state = state.clone();
                    let cancellation = cancellation.clone();
                    client_tasks.spawn(async move {
                        if let Err(error) = serve_client(stream, metadata, state, cancellation).await {
                            tracing::debug!(error = format!("{error:#}"), "daemon client disconnected");
                        }
                    });
                }
                completed = client_tasks.join_next(), if !client_tasks.is_empty() => {
                    if let Some(Err(error)) = completed {
                        tracing::warn!(%error, "daemon client task failed");
                    }
                }
                update = update_feed.next() => {
                    progress.phase(ServingPhase::SessionUpdate);
                    // The feed says why it ended. A shutdown also stops the
                    // continuation service and closes this channel, so a
                    // closed channel is not evidence of a failure.
                    let Some(update) = update? else { break };
                    if let Some(raw) = update.raw_observation.as_ref()
                        && raw.native_session_is_ready()
                        && let Some(build) = update.view.snapshot.as_ref().and_then(|snapshot| snapshot.worker_build.clone())
                    {
                        let observation = {
                            let owner = state.owner();
                            owner.controller().state.sessions.get(&update.session_id).and_then(|session| {
                                Some((session.last_profile.clone(), mj_controller::controller::profile_config::observation_check(session.target.as_ref()?)?))
                            })
                        };
                        if let Some((profile, check)) = observation {
                            let raw = raw.clone();
                            let state = state.clone();
                            client_tasks.spawn(async move {
                                let Ok(_activity) = mj_controller::upgrade::activity("profile choice cache") else { return; };
                                match mj_controller::controller::profile_config::observe(profile.clone(), build, raw, check).await {
                                    Ok(true) => {
                                        if let Some(backend) = state.quota_report_backend() {
                                            backend.profile_catalog().reread_failed(&profile);
                                        }
                                    }
                                    Ok(false) => {},
                                    Err(error) => tracing::warn!(%error, "could not cache observed profile choices"),
                                }
                            });
                        }
                    }
                    if let Some((detail, observed_updated_at)) =
                        state.missing_target_record(&update.session_id, &update.view)
                    {
                        let state = state.clone();
                        let session_id = update.session_id.clone();
                        client_tasks.spawn(async move {
                            // Shutdown cancels this task. An uncommitted write
                            // is rediscovered from the next daemon's actor.
                            state.persist_missing_target(
                                &session_id, detail, observed_updated_at,
                            ).await;
                        });
                    }
                    // Every session's view passes here whether or not anything is
                    // attached, which is exactly what an automatic review needs to
                    // see: the turn that just finished.
                    // The continuation completion gate has already notified review.
                    state.publish_session(update.session_id, update.view).await?;
                    // State is published before waking the delivery owner, so
                    // its readiness check observes the same session update.
                    mj_controller::mailbox_outbox::notify_mailbox_outbox_changed();
                }
            }
        }
        Ok(())
    }
    .await;

    progress.phase(ServingPhase::Shutdown);
    let mut epilogue = EpilogueClock::start();
    epilogue_started.store(true, Ordering::Release);
    spawn_shutdown_watchdog(Some(api_endpoint.clone()));
    // Idle exit and fallible loop exits do not arrive through the termination
    // coordinator. Stop every daemon-owned task before closing the sole writer.
    cancellation.cancel();
    if let Err(error) = tool_detail_backfill.await {
        tracing::warn!(%error, "tool detail backfill task failed");
    }
    if let Err(error) = turn_selection_backfill.await {
        tracing::warn!(%error, "turn selection reconciliation task failed");
    }
    epilogue.record(
        &mut outcome,
        "join auto AFK timer",
        match auto_afk_outcome {
            Some(result) => result,
            None => auto_afk
                .await
                .context("auto AFK task panicked")
                .and_then(|result| result),
        },
    );
    epilogue.record(
        &mut outcome,
        "join API activity cleanup",
        activity_cleanup.await.map_err(anyhow::Error::from),
    );
    epilogue.record(
        &mut outcome,
        "join mailbox outbox service",
        match mailbox_outcome {
            Some(result) => result,
            None => mailbox_task
                .await
                .context("mailbox outbox service failed")
                .and_then(|result| result),
        },
    );
    epilogue.record(
        &mut outcome,
        "shut down Wolf Guardian classifier",
        guardian_classifier.shutdown().await,
    );
    epilogue.record(
        &mut outcome,
        "join GitHub watch service",
        match github_watch_outcome {
            Some(result) => result,
            None => github_watch_task
                .await
                .context("GitHub watch service failed")
                .and_then(|result| result),
        },
    );
    epilogue.record(
        &mut outcome,
        "join notification service",
        match alert_outcome {
            Some(result) => result,
            None => alert_task
                .await
                .context("notification service failed")
                .and_then(|result| result),
        },
    );
    // Worker upgrade preparation does not hold up a handoff and may still be
    // running. Stop it first; the next daemon starts it again.
    // Closing the shared gate also cancels other background holders.
    epilogue.record(
        &mut outcome,
        "shut down worker upgrade coordinator",
        worker_upgrades.shutdown().await,
    );
    epilogue.record(
        &mut outcome,
        "join continuation service",
        update_feed.join().await,
    );
    epilogue.record(
        &mut outcome,
        "join delegation coordinator",
        match delegation_outcome {
            Some(result) => result,
            None => delegation_task
                .await
                .map_err(anyhow::Error::from)
                .and_then(|result| result),
        },
    );
    drop(interrupted_close_tx);
    epilogue.record(
        &mut outcome,
        "remove daemon metadata",
        remove_daemon_metadata(&daemon_metadata_path),
    );
    epilogue.record(
        &mut outcome,
        "remove HTTP API metadata",
        remove_owned_api_endpoint(&api_endpoint),
    );
    epilogue.record(
        &mut outcome,
        "shut down code review host",
        state
            .review_host()
            .shutdown()
            .await
            .map_err(anyhow::Error::msg),
    );
    epilogue.record(
        &mut outcome,
        "join CPU publication",
        cpu_publication.await.map_err(anyhow::Error::from),
    );
    record_daemon_cleanup(
        &mut outcome,
        "join project discovery",
        project_catalog.await.map_err(anyhow::Error::from),
    );
    epilogue.record(
        &mut outcome,
        "join controller target refresher",
        target_refresh.await.map_err(anyhow::Error::new),
    );
    epilogue.record(
        &mut outcome,
        "join store compatibility watch",
        compatibility_watch.await.map_err(anyhow::Error::new),
    );
    epilogue.record(
        &mut outcome,
        "join reviewer prewarm",
        reviewer_prewarm.await.map_err(anyhow::Error::new),
    );
    #[cfg(unix)]
    epilogue.record(
        &mut outcome,
        "join quota harness prewarm",
        quota_harness_prewarm.await.map_err(anyhow::Error::new),
    );
    epilogue.record(
        &mut outcome,
        "join container image refresher",
        image_refresh.await.map_err(anyhow::Error::new),
    );
    if let Some(apple_container_startup) = apple_container_startup {
        epilogue.record(
            &mut outcome,
            "join Apple container startup",
            apple_container_startup.await.map_err(anyhow::Error::new),
        );
    }
    epilogue.record(
        &mut outcome,
        "join capacity service",
        capacity_service.await.map_err(anyhow::Error::new),
    );
    epilogue.record(
        &mut outcome,
        "join availability service",
        match availability_outcome {
            Some(result) => result,
            None => availability
                .await
                .context("availability service failed")
                .and_then(std::convert::identity),
        },
    );
    epilogue.record(
        &mut outcome,
        "join notification pruning",
        notification_pruning
            .await
            .context("notification pruning task panicked")
            .and_then(std::convert::identity),
    );
    epilogue.record(
        &mut outcome,
        "join Jev notice publisher",
        jev_notices.await.map_err(anyhow::Error::new),
    );
    epilogue.record(
        &mut outcome,
        "join loopback HTTP API",
        match api_outcome {
            Some(result) => result,
            None => api_task
                .await
                .context("loopback HTTP API task failed")
                .and_then(std::convert::identity),
        },
    );
    if let Some(phone_task) = phone_task {
        epilogue.record(
            &mut outcome,
            "join phone server",
            phone_task.await.map_err(anyhow::Error::new),
        );
    }

    client_tasks.abort_all();
    while let Some(result) = client_tasks.join_next().await {
        if let Err(error) = result
            && !error.is_cancelled()
        {
            record_daemon_cleanup(
                &mut outcome,
                "join daemon client task",
                Err(anyhow::Error::new(error)),
            );
        }
    }
    epilogue.record(&mut outcome, "join daemon client tasks", Ok(()));
    epilogue.record(
        &mut outcome,
        "cancel daemon lifecycle operations",
        state.cancel_and_wait_lifecycles().await,
    );
    epilogue.record(
        &mut outcome,
        "drain startup prompts",
        state.cancel_and_join_startup_prompts().await,
    );
    if let Some(reconciliation) = reconciliation {
        epilogue.record(
            &mut outcome,
            "join interrupted lifecycle reconciliation",
            reconciliation.await.map_err(anyhow::Error::new),
        );
    }
    if let Some(tombstone_sweep) = tombstone_sweep {
        epilogue.record(
            &mut outcome,
            "join lost-session discard sweep",
            tombstone_sweep.await.map_err(anyhow::Error::new),
        );
    }
    mirror_sweep_cancellation.cancel();
    epilogue.record(
        &mut outcome,
        "join session mirror sweep",
        mirror_sweep.await.map_err(anyhow::Error::new),
    );
    epilogue.record(
        &mut outcome,
        "join checkpoint leftover sweep",
        checkpoint_sweep.await.map_err(anyhow::Error::new),
    );
    epilogue.record(
        &mut outcome,
        "join host snapshot cache expiry",
        host_snapshot_cache_expiry.await.map_err(anyhow::Error::new),
    );
    for interrupted_close_task in interrupted_close_tasks {
        epilogue.record(
            &mut outcome,
            "join interrupted close recovery",
            interrupted_close_task.await.map_err(anyhow::Error::new),
        );
    }
    epilogue.record(
        &mut outcome,
        "shut down controller daemon session manager",
        manager_shutdown.shutdown().await,
    );
    epilogue.record(
        &mut outcome,
        "drain role assignment sync",
        state.shutdown_role_sync().await,
    );
    epilogue.finish();
    outcome
}

/// Log a startup phase that took long enough to matter, so a slow start after
/// an upgrade records where its time went.
/// One line naming how many session relay actors the daemon starts at once and
/// what kind of target each reaches, so a slow start can be read against the
/// size of its reconnect burst.
fn log_relay_actors_launched(targets: &[mj_controller::session_manager::RelaySessionTarget]) {
    let mut by_kind = BTreeMap::<&'static str, usize>::new();
    for target in targets {
        let kind = target.worker_recovery.as_ref().map_or("unknown", |plan| {
            mj_core::targets::locator_kind_name(&plan.source_target)
        });
        *by_kind.entry(kind).or_default() += 1;
    }
    tracing::info!(
        actors = targets.len(),
        by_target_kind = ?by_kind,
        "daemon startup: session relay actors launched"
    );
}

fn log_startup_phase(phase: &'static str, started: Instant) {
    let took = started.elapsed();
    if took >= EpilogueClock::LOGGED_STEP {
        tracing::info!(
            phase,
            duration_ms = took.as_millis(),
            "daemon startup phase finished"
        );
    }
}

/// Sessions whose record is nothing but a tombstone: they ended without a
/// target and without a checkpoint, so the record offers no action but its own
/// removal. `DestroyedWithDataLoss` only ever comes from an older build.
pub(super) fn tombstone_session_ids(controller: &Controller) -> Vec<String> {
    controller
        .state
        .sessions
        .values()
        .filter(|session| {
            matches!(
                session.state,
                SessionState::Lost | SessionState::DestroyedWithDataLoss
            )
        })
        .map(|session| session.id.clone())
        .collect()
}

async fn reconcile_turn_selections(cancellation: CancellationToken) {
    let drain = mj_controller::upgrade::gate().wait_until_draining();
    tokio::pin!(drain);
    tokio::select! {
        biased;
        () = cancellation.cancelled() => return,
        () = &mut drain => return,
        () = mj_controller::upgrade::wait_for_startup_recovery() => {}
    }
    let result = async {
        let mut session_after = String::new();
        let mut command_after: Option<String> = None;
        'sessions: loop {
            tokio::select! {
                biased;
                () = cancellation.cancelled() => break,
                () = &mut drain => break,
                () = tokio::task::yield_now() => {}
            }
            let scan_session = session_after.clone();
            let scan_command = command_after.clone();
            let scan = mj_core::runtime::spawn_blocking(move || {
                mj_controller::database::next_legacy_turn_selection_session(
                    &scan_session,
                    scan_command.as_deref(),
                )
            })
            .await??;
            let (session, frontier) = match scan {
                mj_controller::database::LegacyTurnSelectionScan::Done => break,
                mj_controller::database::LegacyTurnSelectionScan::Continue {
                    session_after: next_session,
                    command_after: next_command,
                } => {
                    session_after = next_session;
                    command_after = Some(next_command);
                    continue;
                }
                mj_controller::database::LegacyTurnSelectionScan::Found {
                    session_id,
                    frontier,
                } => {
                    session_after = session_id.clone();
                    command_after = None;
                    (session_id, frontier)
                }
            };
            let mut after = 0;
            loop {
                tokio::select! {
                    biased;
                    () = cancellation.cancelled() => break 'sessions,
                    () = &mut drain => break 'sessions,
                    () = tokio::task::yield_now() => {}
                }
                let id = session.clone();
                match mj_core::runtime::spawn_blocking(move || {
                    mj_controller::database::reconcile_legacy_turn_selections_batch(&id, after, frontier)
                }).await? {
                    Ok(Some(next)) => after = next,
                    Ok(None) => break,
                    Err(error) => {
                        tracing::warn!(%session, error = %format!("{error:#}"), "could not reconcile turn selections");
                        break;
                    }
                }
            }
        }
        Ok::<(), anyhow::Error>(())
    }.await;
    if let Err(error) = result {
        tracing::warn!(error = %format!("{error:#}"), "could not scan legacy turn selections");
    }
}

/// Stop between batches on either handoff or normal shutdown. Every committed
/// batch is durable progress, so the next daemon can rediscover any remainder.
async fn backfill_tool_details(cancellation: CancellationToken) {
    let drain = mj_controller::upgrade::gate().wait_until_draining();
    tokio::pin!(drain);
    tokio::select! {
        biased;
        () = cancellation.cancelled() => return,
        () = &mut drain => return,
        () = mj_controller::upgrade::wait_for_startup_recovery() => {}
    }

    let result = async {
        let mut session_after = String::new();
        'sessions: loop {
            tokio::select! {
                biased;
                () = cancellation.cancelled() => break,
                () = &mut drain => break,
                () = tokio::task::yield_now() => {}
            }
            let next = mj_core::runtime::spawn_blocking(move || {
                mj_controller::database::next_tool_detail_backfill_session(&session_after)
            }).await??;
            let Some((session_id, frontier)) = next else { break };
            session_after = session_id.clone();
            let mut row_after = None;
            loop {
                tokio::select! {
                    biased;
                    () = cancellation.cancelled() => break 'sessions,
                    () = &mut drain => break 'sessions,
                    () = tokio::task::yield_now() => {}
                }
                let id = session_id.clone();
                let result = mj_core::runtime::spawn_blocking(move || {
                    mj_controller::database::backfill_tool_details_batch(&id, frontier, row_after)
                }).await?;
                match result {
                    Ok(Some(cursor)) => row_after = Some(cursor),
                    Ok(None) => break,
                    Err(error) => {
                        tracing::warn!(%session_id, error = %format!("{error:#}"), "could not backfill tool details");
                        break;
                    }
                }
            }
        }
        Ok::<(), anyhow::Error>(())
    }.await;
    if let Err(error) = result {
        tracing::warn!(error = %format!("{error:#}"), "could not scan sessions for tool detail backfill");
    }
}

/// A service can observe cancellation and finish before the serving loop
/// selects its own cancellation branch. The shared token owns that decision;
/// selecting a completed task alone does not mean the service failed.
async fn supervise_service(
    task: &mut tokio::task::JoinHandle<Result<()>>,
    outcome: &mut Option<Result<()>>,
    cancellation: &CancellationToken,
    service: &'static str,
) -> Result<()> {
    let result = task.await;
    // Preserve errors for the epilogue even during an orderly shutdown, and
    // record the consumed join so cleanup never polls the task a second time.
    *outcome = Some(
        result
            .with_context(|| format!("{service} failed"))
            .and_then(std::convert::identity),
    );
    if cancellation.is_cancelled() {
        return Ok(());
    }
    anyhow::bail!("{service} stopped unexpectedly")
}

fn remove_owned_api_endpoint(owned: &ApiEndpointMetadata) -> Result<()> {
    remove_api_endpoint_if_matching(|endpoint| {
        endpoint.pid == owned.pid
            && endpoint.instance_id == owned.instance_id
            && endpoint.address == owned.address
            && endpoint.token == owned.token
    })
}

pub(super) fn remove_daemon_metadata(path: &Path) -> Result<()> {
    match fs::remove_file(path) {
        Ok(()) => Ok(()),
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => Ok(()),
        Err(error) => Err(error).with_context(|| format!("remove {}", path.display())),
    }
}

/// Keep the event-loop failure as the primary result while still running and
/// reporting every cleanup step. If the loop ended normally, the first
/// cleanup failure becomes the daemon's result.
/// Times the shutdown epilogue, so a slow exit, such as the end of an upgrade
/// handoff, records which step took the time.
struct EpilogueClock {
    began: Instant,
    step: Instant,
}

impl EpilogueClock {
    /// Steps shorter than this are not logged.
    const LOGGED_STEP: Duration = Duration::from_millis(250);

    fn start() -> Self {
        let now = Instant::now();
        tracing::info!("daemon shutdown began");
        Self {
            began: now,
            step: now,
        }
    }

    /// Record `cleanup`, the result of the step that just finished. Steps run
    /// one after another, so the time since the previous one is this step's.
    fn record(&mut self, outcome: &mut Result<()>, operation: &'static str, cleanup: Result<()>) {
        let took = self.step.elapsed();
        if took >= Self::LOGGED_STEP {
            tracing::info!(
                step = operation,
                duration_ms = took.as_millis(),
                "daemon shutdown step finished"
            );
        }
        record_daemon_cleanup(outcome, operation, cleanup);
        self.step = Instant::now();
    }

    fn finish(self) {
        tracing::info!(
            duration_ms = self.began.elapsed().as_millis(),
            "daemon shutdown finished"
        );
    }
}

pub(super) fn record_daemon_cleanup(
    outcome: &mut Result<()>,
    operation: &'static str,
    cleanup: Result<()>,
) {
    let Err(error) = cleanup else {
        return;
    };
    let error = error.context(operation);
    if outcome.is_ok() {
        *outcome = Err(error);
    } else {
        tracing::warn!(error = format!("{error:#}"), "daemon cleanup step failed");
    }
}

/// Bounds the epilogue below.
///
/// The daemon leaves on its own long before this fires: a graceful exit
/// returns from `run_daemon_process`, the process exits 0, and this task dies
/// with the runtime. It exists so no unwinding step can hold the process open
/// past the deadline its clients wait on, whatever the cause of the shutdown.
fn spawn_shutdown_watchdog(api_endpoint: Option<ApiEndpointMetadata>) {
    mj_core::runtime::spawn(async move {
        tokio::time::sleep(SHUTDOWN_FORCE_EXIT_TIMEOUT).await;
        tracing::error!(
            seconds = SHUTDOWN_FORCE_EXIT_TIMEOUT.as_secs(),
            "daemon shutdown did not finish in time; exiting"
        );
        // The metadata file points clients at a process that is about to stop
        // answering. Removing it is what the epilogue would have done.
        if let Err(error) = remove_daemon_metadata(&metadata_path()) {
            tracing::warn!(%error, "could not remove daemon metadata before the forced exit");
        }
        if let Some(endpoint) = api_endpoint
            && let Err(error) = remove_owned_api_endpoint(&endpoint)
        {
            tracing::warn!(%error, "could not remove API metadata before the forced exit");
        }
        // 128 + signal is reserved for exits that really were signalled.
        std::process::exit(1);
    });
}

pub(super) fn enqueue_removed_hosts(
    state: &Arc<RuntimeState>,
    tasks: &mut tokio::task::JoinSet<String>,
    inflight: &mut std::collections::HashSet<String>,
) {
    for (id, updated_at) in state.removed_host_observations() {
        if inflight.insert(id.clone()) {
            let state = state.clone();
            tasks.spawn(async move {
                state
                    .persist_removed_host(
                        &id,
                        "Session target was removed from configuration".into(),
                        updated_at,
                    )
                    .await;
                id
            });
        }
    }
}

pub(super) fn spawn_manager_target_refresher(
    targets: tokio::sync::watch::Sender<Vec<mj_controller::session_manager::RelaySessionTarget>>,
    cancellation: CancellationToken,
    state: Arc<RuntimeState>,
) -> tokio::task::JoinHandle<()> {
    mj_core::runtime::spawn(async move {
        let mut committed = state
            .committed
            .as_ref()
            .expect("daemon owns the writer")
            .clone();
        let mut revisions = state.revisions();
        let mut profile_updates = state
            .session_manager
            .credential_wakes
            .subscribe_profile_updates();
        let mut refresh = tokio::time::interval(Duration::from_millis(500));
        refresh.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
        let mut installed = None;
        let mut credential_installed = None;
        let mut auth = crate::pollers::ProviderAuthCache::default();
        let mut auth_profiles = None;
        let mut staged_sources = None;
        let mut removed_tasks = tokio::task::JoinSet::new();
        let mut removed_inflight = std::collections::HashSet::new();
        // Startup recovery loaded the sessions before this refresher starts.
        // Verify configuration is still readable before using it as evidence.
        let startup_config_matches = match mj_core::runtime::spawn_blocking(Config::load).await {
            Ok(Ok(config)) => state.owner().controller().config == config,
            Ok(Err(error)) => {
                tracing::warn!(%error, "could not read configuration for startup removed-host observation");
                false
            }
            Err(error) => {
                tracing::error!(%error, "startup configuration reader panicked");
                false
            }
        };
        if startup_config_matches {
            enqueue_removed_hosts(&state, &mut removed_tasks, &mut removed_inflight);
        }
        tokio::select! {
        _ = cancellation.cancelled() => {},
        _ = async {
        loop {
            let inputs = {
                let owner = state.owner();
                if let Err(error) = owner.ensure_available() {
                    tracing::error!(%error, "daemon durable state is unavailable; shutting down");
                    cancellation.cancel();
                    return;
                }
                owner.pollable_worker_inputs()
            };
            let controller = inputs.controller();
            state.session_manager.update_model_policies(&controller.config, &controller.state);
            if !installed
                .as_ref()
                .is_some_and(|current| Arc::ptr_eq(current, &inputs))
            {
                let preparation = inputs.clone();
                let refreshed =
                    match mj_core::runtime::spawn_blocking(move || preparation.prepare()).await {
                        Ok(targets) => targets,
                        Err(error) => {
                            tracing::error!(%error, "worker target preparation failed");
                            cancellation.cancel();
                            return;
                        }
                    };
                let retained = refreshed
                    .iter()
                    .map(|target| target.session_id.clone())
                    .collect::<BTreeSet<_>>();
                let views_dropped = {
                    let mut owner = state.owner();
                    // A lifecycle may have claimed a target while its commands
                    // were being prepared. Only the owner can authorize install.
                    if !Arc::ptr_eq(&owner.pollable_worker_inputs(), &inputs) {
                        continue;
                    }
                    if installed.is_none() {
                        log_relay_actors_launched(&refreshed);
                    }
                    targets.send_if_modified(|current| {
                        if *current == refreshed {
                            false
                        } else {
                            *current = refreshed;
                            true
                        }
                    });
                    // Same lock as the install, so a view is published only
                    // while its actor is still wanted.
                    state
                        .rejected_logins
                        .lock()
                        .expect("rejected logins poisoned")
                        .retain_held_logins(|id| retained.contains(id));
                    owner.install_relay_sessions(retained.clone())
                };
                if views_dropped {
                    state.publish_revision();
                }
                state.review_host().retain_sessions(retained);
                installed = Some(inputs.clone());
            }
            // Publish worker targets before probing profile homes for credential sync.
            let config = controller.config;
            if auth_profiles.as_ref() != Some(&config.profiles) {
                let mut cache = auth.clone();
                let profiles = config.profiles.clone();
                match mj_core::runtime::spawn_blocking(move || {
                    cache.refresh(&config);
                    cache
                })
                .await
                {
                    Ok(cache) => {
                        auth = cache;
                        auth_profiles = Some(profiles);
                    }
                    Err(error) => {
                        tracing::error!(%error, "provider refresh task stopped");
                        cancellation.cancel();
                        return;
                    }
                }
            }
            let closing = state.owner().close_requested.clone();
            if !staged_sources
                .as_ref()
                .is_some_and(|(current, _)| Arc::ptr_eq(current, &inputs))
            {
                let staging = inputs.clone();
                let wakes = state.session_manager.credential_wakes.clone();
                let probe_cancellation = cancellation.clone();
                match mj_core::runtime::spawn_blocking(move || staging.staged_credentials_with_cache(Some(&wakes), Some(&probe_cancellation), false)).await {
                    Ok(staged) => staged_sources = Some((inputs.clone(), staged)),
                    Err(error) => {
                        tracing::error!(%error, "credential staging observation stopped");
                        cancellation.cancel();
                        return;
                    }
                }
            }
            let staged = &staged_sources
                .as_ref()
                .expect("credential sources observed")
                .1;
            let credential_key = (
                inputs.clone(),
                auth.schemes.clone(),
                closing.clone(),
                staged.clone(),
            );
            if !credential_installed.as_ref().is_some_and(
                |(current, schemes, closed, previous_staged)| {
                    Arc::ptr_eq(current, &inputs)
                        && *schemes == auth.schemes
                        && *closed == closing
                        && previous_staged == staged
                },
            ) {
                let preparation = inputs.clone();
                let schemes = auth.schemes.clone();
                let staged = staged.clone();
                let prepared = match mj_core::runtime::spawn_blocking(move || {
                    preparation.prepare_credentials(&schemes, &staged)
                })
                .await
                {
                    Ok(targets) => targets,
                    Err(error) => {
                        tracing::error!(%error, "credential target preparation stopped");
                        cancellation.cancel();
                        return;
                    }
                };
                if !state.owner().install_credentials(
                    &inputs,
                    &closing,
                    prepared,
                    &state.credential_targets,
                    Some(&state.session_manager.credential_wakes),
                ) {
                    continue;
                }
                credential_installed = Some(credential_key);
            }
            tokio::select! {
                _ = cancellation.cancelled() => return,
                result = removed_tasks.join_next(), if !removed_tasks.is_empty() => {
                    match result {
                        Some(Ok(id)) => { removed_inflight.remove(&id); }
                        Some(Err(error)) => { tracing::error!(%error, "removed-host observation stopped"); removed_inflight.clear(); }
                        None => {}
                    }
                }
                changed = committed.changed() => {
                    if changed.is_err() {
                        tracing::error!("database publication feed stopped");
                        cancellation.cancel();
                        return;
                    }
                    state.publish_revision();
                }
                changed = revisions.changed() => {
                    if changed.is_err() { return; }
                }
                changed = profile_updates.changed() => {
                    if changed.is_err() { return; }
                    staged_sources = None;
                }
                _ = refresh.tick() => {
                    let staging = inputs.clone();
                    let wakes = state.session_manager.credential_wakes.clone();
                    let probe_cancellation = cancellation.clone();
                    let staged = match mj_core::runtime::spawn_blocking(move || {
                        staging.staged_credentials_with_cache(Some(&wakes), Some(&probe_cancellation), true)
                    }).await {
                        Ok(staged) => staged,
                        Err(error) => {
                            tracing::error!(%error, "credential staging observation stopped");
                            cancellation.cancel();
                            return;
                        }
                    };
                    let mut inactivity = state.config_mutation.lock().await;
                    let mut cache = auth.clone();
                    let preference_owner = state.clone();
                    let refreshed = mj_core::runtime::spawn_blocking(move || {
                        let config = Config::load()?;
                        let recent_changed = {
                            // Serialize the cache refresh with create's persisted write so
                            // a refresh cannot reinstall an older file snapshot.
                            let _preferences_update = preference_owner.recent_launch_update.lock().unwrap_or_else(PoisonError::into_inner);
                            let recent = mj_core::go::GoPreferences::load(&mj_core::go::GoPreferences::path())?.recent;
                            preference_owner.recent_launch.send_if_modified(|held| {
                                if *held == recent { return false; }
                                *held = recent;
                                true
                            })
                        };
                        cache.refresh(&config);
                        Ok::<_, anyhow::Error>((config, cache, recent_changed))
                    }).await;
                    match refreshed {
                        Ok(Ok((config, cache, recent_changed))) => {
                            state.configure_inactivity(&mut inactivity, config.advanced.auto_afk_minutes);
                            staged_sources = Some((inputs.clone(), staged));
                            auth = cache;
                            auth_profiles = Some(config.profiles.clone());
                            state.review_config.lock().unwrap_or_else(PoisonError::into_inner)
                                .clone_from(&config.review);
                            let changed = {
                                let mut owner = state.owner();
                                let changed = owner.controller().config != config;
                                owner.install_config(config);
                                changed
                            };
                            if changed || recent_changed { state.publish_revision(); }
                            enqueue_removed_hosts(&state, &mut removed_tasks, &mut removed_inflight);

                        }
                        Ok(Err(error)) => {
                            tracing::warn!(error = format!("{error:#}"), "could not refresh daemon configuration");
                        }
                        Err(error) => {
                            tracing::error!(%error, "daemon configuration reader failed");
                            cancellation.cancel();
                            return;
                        }
                    }
                }
            }
        }
        } => {}
        }
    })
}

/// Store compatibility is a mandatory guard, independent of optional profile,
/// target and credential preparation. A mismatch owns daemon cancellation.
fn spawn_store_compatibility_watch(cancellation: CancellationToken) -> tokio::task::JoinHandle<()> {
    mj_core::runtime::spawn(async move {
        let mut interval = tokio::time::interval(Duration::from_millis(500));
        interval.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
        loop {
            tokio::select! {
                _ = cancellation.cancelled() => return,
                _ = interval.tick() => {}
            }
            let check =
                mj_core::runtime::spawn_blocking(mj_controller::database::check_read_compatibility);
            let result = tokio::select! {
                _ = cancellation.cancelled() => return,
                result = check => result,
            };
            match result {
                Ok(Ok(())) => {}
                Ok(Err(error))
                    if error
                        .chain()
                        .any(|cause| cause.downcast_ref::<StoreSchemaMismatch>().is_some()) =>
                {
                    tracing::error!(%error, "daemon store schema diverged underneath the daemon; shutting down");
                    cancellation.cancel();
                    return;
                }
                Ok(Err(error)) => tracing::warn!(
                    error = format!("{error:#}"),
                    "could not check daemon store compatibility"
                ),
                Err(error) => {
                    tracing::error!(%error, "daemon store compatibility reader failed");
                    cancellation.cancel();
                    return;
                }
            }
        }
    })
}

/// Start Apple's container service when a configured Apple target makes it
/// useful. This runs beside daemon startup so a slow launchd registration or
/// first health check cannot hold the daemon's event loop or serving phase.
fn spawn_apple_container_startup(
    state: Arc<RuntimeState>,
    cancellation: CancellationToken,
    settled: CancellationToken,
    apple_target_configured: bool,
) -> Option<tokio::task::JoinHandle<()>> {
    if !cfg!(target_os = "macos") || !apple_target_configured {
        settled.cancel();
        return None;
    }
    Some(mj_core::runtime::spawn(async move {
        // Every way out of this task, a panic included, settles the start.
        let _settled = settled.drop_guard();
        let command_cancelled = Arc::new(AtomicBool::new(false));
        let executor = CancellableProcessExecutor::new(command_cancelled.clone())
            .with_deadline(Duration::from_secs(90));
        let mut startup = mj_core::runtime::spawn_blocking(move || {
            if !mj_controller::targets::program_on_path(
                "container",
                std::env::var_os("PATH").as_deref(),
            ) {
                return Ok(None);
            }
            mj_controller::targets::ensure_apple_container_runtime(None, &executor).map(Some)
        });
        let result = tokio::select! {
            result = &mut startup => result
                .context("Apple container startup task panicked")
                .and_then(std::convert::identity),
            () = cancellation.cancelled() => {
                command_cancelled.store(true, Ordering::Release);
                let _ = startup.await;
                tracing::debug!("Apple container startup cancelled with the daemon");
                return;
            }
        };
        match result {
            Ok(None) | Ok(Some(mj_controller::targets::AppleContainerRuntime::Running)) => {}
            Ok(Some(mj_controller::targets::AppleContainerRuntime::Started)) => {
                state.push_notice("", "Started the Apple container runtime.");
            }
            Err(error) if cancellation.is_cancelled() => {
                tracing::debug!(
                    error = format!("{error:#}"),
                    "Apple container startup stopped with the daemon"
                );
            }
            Err(error) if mj_controller::controller::is_missing_command(&error) => {
                tracing::debug!(
                    error = format!("{error:#}"),
                    "Apple container is not installed; skipping runtime startup"
                );
            }
            Err(error) => {
                tracing::warn!(
                    error = format!("{error:#}"),
                    "could not start the Apple container runtime during daemon startup"
                );
                state.push_notice(
                    "",
                    format!(
                        "Could not start the Apple container runtime: {error:#}. \
                         Run `container system start` manually."
                    ),
                );
            }
        }
    }))
}

pub(super) async fn refresh_runtime_controller(state: &RuntimeState) {
    if let Err(error) = state.reload_controller().await {
        tracing::warn!(
            error = format!("{error:#}"),
            "could not refresh daemon controller state"
        );
    }
}

#[cfg(test)]
mod tests {
    #[test]
    fn manual_store_owner_clears_previous_managed_launch() {
        let dir = tempfile::tempdir().unwrap();
        let layout = mj_core::config::DataLayout::at(dir.path());
        std::fs::write(layout.daemon_store_owner(), "a".repeat(64)).unwrap();
        let _fence =
            mj_core::file_lock::FileLock::acquire_blocking(&layout.daemon_store_fence_lock())
                .unwrap();
        // The test exercises the update under an exclusive store lock as startup does.
        let _store =
            mj_core::file_lock::FileLock::acquire_blocking(&layout.controller_lock()).unwrap();
        super::update_store_owner(&layout, None).unwrap();
        assert!(!layout.daemon_store_owner().exists());
    }

    use super::*;

    #[test]
    fn unusable_launch_sidecar_does_not_block_startup_or_shutdown() {
        let directory = tempfile::tempdir().unwrap();
        let sidecar = directory.path().join("daemon-launch");
        std::fs::create_dir(&sidecar).unwrap();
        let id = "a".repeat(64);
        for launch_id in [None, Some(id.as_str())] {
            assert!(update_daemon_launch_sidecar(&sidecar, launch_id, None).is_err());
            maintain_daemon_launch_sidecar(&sidecar, launch_id, None);
            assert!(sidecar.is_dir());
        }
    }

    #[test]
    fn untracked_daemon_retires_predecessor_launch_sidecar() {
        let directory = tempfile::tempdir().unwrap();
        let sidecar = directory.path().join("daemon-launch");
        let predecessor = mj_core::daemon_exit::DaemonLaunch {
            pid: 42,
            launch_id: "a".repeat(64),
            log_file: None,
        };
        std::fs::write(&sidecar, serde_json::to_vec(&predecessor).unwrap()).unwrap();
        update_daemon_launch_sidecar(&sidecar, None, None).unwrap();
        assert!(!sidecar.exists());
        update_daemon_launch_sidecar(&sidecar, None, None).unwrap();
        let next_id = "b".repeat(64);
        let log = "mj-daemon-20261106T163501.626Z-42.log";
        update_daemon_launch_sidecar(&sidecar, Some(&next_id), Some(log)).unwrap();
        let next: mj_core::daemon_exit::DaemonLaunch =
            serde_json::from_slice(&std::fs::read(&sidecar).unwrap()).unwrap();
        assert_eq!(next.pid, std::process::id());
        assert_eq!(next.launch_id, next_id);
        assert_eq!(next.log_file.as_deref(), Some(log));
        maintain_daemon_launch_sidecar(&sidecar, None, None);
        assert!(!sidecar.exists());
    }

    // Hard-won: #1383: a service finishing on cancellation made clean daemon shutdown fail.
    #[tokio::test]
    async fn service_completion_selected_before_shutdown_is_not_unexpected() {
        let cancellation = CancellationToken::new();
        let stop = cancellation.clone();
        let mut task = mj_core::runtime::spawn(async move {
            stop.cancelled().await;
            Ok(())
        });
        cancellation.cancel();
        // Both select branches must be ready. Force the service branch to win,
        // reproducing the daemon's losing order without scheduler timing.
        while !task.is_finished() {
            tokio::task::yield_now().await;
        }
        let mut outcome = None;
        tokio::select! {
            biased;
            result = supervise_service(&mut task, &mut outcome, &cancellation, "GitHub watch service") => result.unwrap(),
            () = cancellation.cancelled() => panic!("service completion must win"),
        }
        outcome.unwrap().unwrap();
    }

    #[tokio::test]
    async fn service_completion_while_serving_is_unexpected() {
        let cancellation = CancellationToken::new();
        let mut task = mj_core::runtime::spawn(async { Ok(()) });
        let mut outcome = None;
        let error = supervise_service(
            &mut task,
            &mut outcome,
            &cancellation,
            "GitHub watch service",
        )
        .await
        .unwrap_err();
        assert_eq!(
            error.to_string(),
            "GitHub watch service stopped unexpectedly"
        );
        outcome.unwrap().unwrap();
    }

    #[tokio::test]
    async fn service_failure_during_shutdown_is_preserved_for_cleanup() {
        let cancellation = CancellationToken::new();
        let stop = cancellation.clone();
        let mut task = mj_core::runtime::spawn(async move {
            stop.cancelled().await;
            anyhow::bail!("service cleanup failed")
        });
        cancellation.cancel();
        let mut outcome = None;
        supervise_service(
            &mut task,
            &mut outcome,
            &cancellation,
            "GitHub watch service",
        )
        .await
        .unwrap();
        let mut daemon_outcome = Ok(());
        record_daemon_cleanup(
            &mut daemon_outcome,
            "join GitHub watch service",
            outcome.unwrap(),
        );
        assert!(format!("{:#}", daemon_outcome.unwrap_err()).contains("service cleanup failed"));
    }

    #[test]
    fn api_listen_address_rejects_non_loopback_outside_container() {
        let host = DaemonPlacement::Host;
        assert_eq!(
            parse_api_listen_address(None, &host).unwrap(),
            SocketAddr::new(IpAddr::V4(Ipv4Addr::LOCALHOST), 0)
        );
        assert_eq!(
            parse_api_listen_address(Some("127.0.0.1:4123"), &host).unwrap(),
            "127.0.0.1:4123".parse().unwrap()
        );
        assert_eq!(
            parse_api_listen_address(Some("[::1]:4123"), &host).unwrap(),
            "[::1]:4123".parse().unwrap()
        );
        let error = parse_api_listen_address(Some("0.0.0.0:4123"), &host).unwrap_err();
        assert!(error.to_string().contains("loopback address"));

        let container = DaemonPlacement::Container {
            name: "mjolnir-daemon".into(),
            runtime: None,
        };
        assert_eq!(
            parse_api_listen_address(Some("0.0.0.0:4123"), &container).unwrap(),
            "0.0.0.0:4123".parse().unwrap()
        );
    }
}
