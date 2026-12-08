use super::*;
use mj_core::targets::SshTrafficClass;

/// Stop the detached worker daemon at `worker_root` without deleting its files.
///
/// The script signals the worker's process group so a wedged ACP child dies
/// with it. Checkpoint then restarts the daemon against the same relay root.
pub fn stop_worker(
    owner: &crate::worker_lifecycle::WorkerPermit,
    executor: &impl CommandExecutor,
    locator: &targets::TargetLocator,
    worker_root: &str,
) -> Result<()> {
    run_owned_worker_stop(owner, executor, locator, worker_root, stop_worker_command)
}

/// Kill a retired worker daemon at `worker_root` at once, without the TERM
/// grace `stop_worker` allows. Only for retirement, where the root is removed
/// next and nothing in it needs an orderly shutdown.
pub fn kill_retired_worker(
    owner: &crate::worker_lifecycle::WorkerPermit,
    executor: &impl CommandExecutor,
    locator: &targets::TargetLocator,
    worker_root: &str,
) -> Result<()> {
    run_owned_worker_stop(owner, executor, locator, worker_root, |locator, root| {
        targets::kill_worker_daemon_script(root).into_locator_command(
            SshTrafficClass::Control,
            locator,
            "kill retired Mjolnir worker daemon",
        )
    })
}

fn run_owned_worker_stop(
    owner: &crate::worker_lifecycle::WorkerPermit,
    executor: &impl CommandExecutor,
    locator: &targets::TargetLocator,
    worker_root: &str,
    command: impl FnOnce(&targets::TargetLocator, &str) -> targets::ControlCommand,
) -> Result<()> {
    ensure!(
        targets::worker_root(locator, owner.session_id())? == worker_root,
        "worker owner does not cover the selected root"
    );
    let command = command(locator, worker_root).unstaged_command();
    let output = run_control_command(executor, locator, owner.session_id(), &command)?;
    mj_core::targets::checked_command_output(&command, output)?;
    Ok(())
}

/// Run a control command (a script from `targets::worker_daemon_*_script` or
/// `targets::stop_worker_daemon_script`), staging the control worker only when
/// the root cannot serve it.
///
/// The script picks, on the target and against the file it is about to run,
/// the root's own `hel` or a staged `hel-control*` that proves it has the
/// subcommand, and exits 78 when none does. The daemon keeps no record of that
/// decision. On 78 this stages the control worker (a hard link to the current
/// build's worker-store entry under the stable name
/// [`targets::control_worker_path`]; the worker never executes it, so this is
/// not a worker swap and needs no swap admission) and reruns the command once.
/// A second 78 is an error: the staged build does not serve the subcommand. A
/// binary that passed the probe and then exits 2 lost a race with an install
/// between probe and exec; that surfaces as the command's ordinary failure and
/// the caller retries it as it would any failed control command.
///
/// Deadlines: the command runs on the caller's executor, deadline included. The
/// staging, meaning publication of the build to the store plus the link (and
/// any wait behind another publication of the same digest), runs without the
/// caller's deadline and keeps its cancellation, because it is the work a
/// stop's timeout does not name. The untimed scope pauses that deadline so the
/// rerun retains its budget.
pub fn run_control_command(
    caller: &impl CommandExecutor,
    locator: &targets::TargetLocator,
    session_id: &str,
    command: &CommandSpec,
) -> Result<mj_core::targets::CommandOutput> {
    targets::run_staged_control_command(caller, &ControlWorker, locator, session_id, command)
}

/// Stages the current build's worker as a root's control worker. Every
/// [`targets::WorkerControlPlan`] is executed with this.
pub struct ControlWorker;

impl targets::ControlWorkerStager for ControlWorker {
    fn stage_control_worker(
        &self,
        caller: &impl CommandExecutor,
        locator: &targets::TargetLocator,
        session_id: &str,
        root: &str,
    ) -> Result<()> {
        stage_control_worker(caller, locator, session_id, root)
    }
}

fn stage_control_worker(
    caller: &impl CommandExecutor,
    locator: &targets::TargetLocator,
    session_id: &str,
    root: &str,
) -> Result<()> {
    let untimed = &targets::WithoutDeadline::new(caller);
    let worker = WorkerInstall::for_target(locator, untimed).with_context(|| {
        format!(
            "the current worker cannot be installed for {root}, so its worker cannot be stopped or probed"
        )
    })?;
    install_worker_binary(
        untimed,
        locator,
        session_id,
        &worker,
        targets::CONTROL_WORKER_NAME,
    )
    .with_context(|| format!("install the current worker for {root}"))
}

/// Probe worker liveness, staging the control worker if the root needs it.
pub fn probe_worker_liveness(
    executor: &impl CommandExecutor,
    locator: &targets::TargetLocator,
    session_id: &str,
    worker_root: &str,
) -> Result<mj_core::targets::CommandOutput> {
    run_control_command(
        executor,
        locator,
        session_id,
        &worker_liveness_command(locator, worker_root).unstaged_command(),
    )
}

/// Read command receipts with the root's own current worker or the daemon's
/// staged control worker while the caller holds lifecycle ownership for the
/// root.
pub fn inspect_worker_receipts(
    executor: &impl CommandExecutor,
    locator: &targets::TargetLocator,
    session_id: &str,
    worker_root: &str,
    command_ids: &[String],
) -> Result<std::collections::BTreeMap<String, bool>> {
    let mut args = vec![
        "worker".into(),
        "inspect-root".into(),
        "--root".into(),
        worker_root.into(),
        "--mode".into(),
        "receipt-check".into(),
    ];
    for id in command_ids {
        args.push("--command-id".into());
        args.push(id.clone());
    }
    let session_worker = targets::posix_quote(&mj_core::target_path::text(
        &mj_core::target_path::join(Path::new(worker_root), Path::new("hel")),
    ));
    let control_worker = targets::posix_quote(&targets::control_worker_path(worker_root));
    let build = targets::posix_quote(mj_core::worker_build::worker_build_id());
    let script = format!(
        "if [ -x {session_worker} ] && [ \"$({session_worker} worker build-id 2>/dev/null)\" = {build} ]; then \
         worker={session_worker}; \
         elif [ -x {control_worker} ] && [ \"$({control_worker} worker build-id 2>/dev/null)\" = {build} ]; then \
         worker={control_worker}; \
         else exit 78; fi\nexec \"$worker\" {}",
        targets::join_remote_command(&args)
    );
    let command = targets::locator_command(
        SshTrafficClass::Control,
        locator,
        vec!["sh".into(), "-c".into(), script],
    )
    .purpose("inspect worker command receipts");
    let output = run_control_command(executor, locator, session_id, &command)?;
    let output = mj_core::targets::checked_command_output(&command, output)?;
    #[derive(serde::Deserialize)]
    struct Receipts {
        handled_commands: std::collections::BTreeMap<String, bool>,
    }
    let result: Receipts =
        serde_json::from_slice(&output.stdout).context("parse relay receipt inspection")?;
    for id in command_ids {
        ensure!(
            result.handled_commands.contains_key(id),
            "inspection omitted receipt {id}"
        );
    }
    Ok(result.handled_commands)
}

/// Restore a stopped Podman target before signaling its worker. Checkpoint
/// recovery uses this instead of assuming every persisted target is running.
pub fn stop_worker_after_target_recovery(
    executor: &impl CommandExecutor,
    locator: &targets::TargetLocator,
    session_id: &str,
    worker_root: &str,
) -> Result<()> {
    let owner = crate::worker_lifecycle::require(session_id)?;
    let target = targets::target_recovery_plan(locator, session_id)?;
    targets::ensure_recovery_target_running(executor, target.as_ref())
        .context("restore Mjolnir worker target")?;
    stop_worker(&owner, executor, locator, worker_root)
}

pub fn stop_worker_command(
    locator: &targets::TargetLocator,
    worker_root: &str,
) -> targets::ControlCommand {
    targets::stop_worker_daemon_script(worker_root).into_locator_command(
        SshTrafficClass::Control,
        locator,
        "stop Mjolnir worker daemon",
    )
}

pub fn worker_liveness_command(
    locator: &targets::TargetLocator,
    worker_root: &str,
) -> targets::ControlCommand {
    targets::worker_daemon_liveness_script(worker_root).into_locator_command(
        SshTrafficClass::Control,
        locator,
        "probe Mjolnir worker daemon liveness",
    )
}

/// Whether a session's worker root holds anything a worker could recover.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum WorkerRecovery {
    /// The root has relay state or a relay journal.
    Recoverable,
    /// The root is absent, or exists without relay state or a journal: no
    /// worker ever got as far as its durable relay there. A checkpoint-only
    /// worker refuses such a root ("checkpoint recovery requires existing
    /// relay state"), so there is nothing to synchronize.
    NothingToRecover,
    /// The probe itself failed (SSH, Podman, a stopped container, a lookup
    /// error), so the root may hold state. Callers must treat this as
    /// recoverable.
    Unknown,
}

/// Reports `recoverable`, `nothing` (present without relay state), or `absent`.
/// Lookup failures exit nonzero; Resume needs absence, not just no relay state.
pub fn worker_recovery_command(locator: &targets::TargetLocator, worker_root: &str) -> CommandSpec {
    directory_probe_command(locator, worker_root, true).purpose("probe Mjolnir worker root")
}

/// Positive directory presence/absence; lookup failures remain errors.
pub fn directory_presence_command(
    locator: &targets::TargetLocator,
    directory: &str,
) -> CommandSpec {
    directory_probe_command(locator, directory, false)
        .purpose("probe retained environment directory")
}

const FIND_LISTED_ENTRY: &str = r#"hel_lists() {
  hel_entries=$1
  shift
  while IFS= read -r hel_entry; do
    for hel_name in "$@"; do
      if [ "$hel_entry" = "$hel_name" ]; then return 0; fi
    done
  done <<MJ_ENTRIES
$hel_entries
MJ_ENTRIES
  return 1
};"#;

fn prove_path_absent(path: &str, answer: &str) -> String {
    // A failed file test is not absence. Climb to a readable ancestor: if
    // its listing contains the next component, the failed lookup is Unknown.
    // Only a readable listing without that component proves absence.
    let mut missing = String::new();
    for path in std::path::Path::new(path).ancestors() {
        let Some(name) = path.file_name() else {
            continue;
        };
        let parent = path
            .parent()
            .filter(|p| !p.as_os_str().is_empty())
            .unwrap_or_else(|| std::path::Path::new("."));
        missing.push_str(&format!(
            "if entries=$(ls -1A {parent}); then \
             if hel_lists \"$entries\" {name} {name}; then exit 1; fi; \
             printf '%s\\n' {answer}; exit 0; fi; ",
            parent = targets::posix_quote(&parent.to_string_lossy()),
            name = targets::posix_quote(&name.to_string_lossy()),
            answer = targets::posix_quote(answer),
        ));
    }
    missing
}

fn directory_probe_command(
    locator: &targets::TargetLocator,
    directory: &str,
    relay_contents: bool,
) -> CommandSpec {
    let missing = prove_path_absent(directory, "absent");
    let present = if relay_contents {
        format!(
            "if hel_lists \"$entries\" resume-checkout-recovery.json resume-checkout-recovery.json; then printf 'checkout-partial\\n'; \
             elif hel_lists \"$entries\" resume-parent-recovery.json resume-parent-recovery.json; then printf 'partial\\n'; \
             elif hel_lists \"$entries\" {artifacts}; then \
             printf 'recoverable\\n'; else printf 'nothing\\n'; fi;",
            artifacts = mj_core::relay::RELAY_ROOT_DURABLE_ARTIFACTS
                .iter()
                .map(|name| targets::posix_quote(name))
                .collect::<Vec<_>>()
                .join(" "),
        )
    } else {
        "printf 'present\\n';".into()
    };
    let script = format!(
        "root={root}; \
         {FIND_LISTED_ENTRY} \
         if [ -d \"$root\" ]; then \
           entries=$(ls -1A \"$root\") || exit 1; {present} \
         else {missing} exit 1; fi",
        root = targets::posix_quote(directory),
    );
    targets::locator_command(
        SshTrafficClass::Control,
        locator,
        vec!["sh".into(), "-c".into(), script],
    )
}

/// Ask the target whether `worker_root` holds anything to recover. Only the
/// install step creates a child's root and only its cleanup removes it, and
/// only a worker that reached its durable relay writes relay state there.
///
/// A worker that is still starting has not written relay state yet, so an
/// empty root counts as nothing to recover only when no worker for it is
/// running afterwards. Liveness is checked after the listing, so a worker that
/// started in between is seen.
pub fn worker_recovery(
    executor: &impl CommandExecutor,
    locator: &targets::TargetLocator,
    session_id: &str,
    worker_root: &str,
) -> WorkerRecovery {
    let answer = |command: CommandSpec| match executor.execute(&command) {
        Ok(output) if output.status == 0 => {
            Some(String::from_utf8_lossy(&output.stdout).trim().to_owned())
        }
        _ => None,
    };
    match answer(worker_recovery_command(locator, worker_root)).as_deref() {
        Some("recoverable" | "partial" | "checkout-partial") => WorkerRecovery::Recoverable,
        Some("nothing" | "absent") => {
            // Unknown keeps the conservative outcome; the log says why.
            let liveness = probe_worker_liveness(executor, locator, session_id, worker_root)
                .and_then(|output| {
                    ensure!(
                        output.status == 0,
                        "worker liveness probe exited with status {}: {}",
                        output.status,
                        String::from_utf8_lossy(&output.stderr).trim()
                    );
                    Ok(String::from_utf8_lossy(&output.stdout).trim().to_owned())
                });
            match liveness.as_deref() {
                Ok("dead") => WorkerRecovery::NothingToRecover,
                Ok("alive" | "starting") => WorkerRecovery::Recoverable,
                Ok(other) => {
                    tracing::warn!(%session_id, %worker_root, answer = other, "worker liveness probe gave an unrecognised answer; recovery stays undetermined");
                    WorkerRecovery::Unknown
                }
                Err(error) => {
                    tracing::warn!(%session_id, %worker_root, error = %format!("{error:#}"), "could not probe worker liveness; recovery stays undetermined");
                    WorkerRecovery::Unknown
                }
            }
        }
        _ => WorkerRecovery::Unknown,
    }
}

/// Print the worker's exit record, or JSON null when it left none. Reads only,
/// so it works on a target whose disk is full.
pub fn worker_exit_record_command(
    locator: &targets::TargetLocator,
    worker_root: &str,
) -> CommandSpec {
    if let Some(ssh) = super::windows::windows_host(locator) {
        return targets::windows_worker_exit_record_command(ssh, worker_root);
    }
    let path = format!("{worker_root}/{}", mj_core::relay::WORKER_EXIT_FILE);
    let missing = prove_path_absent(&path, "null");
    let script = format!(
        "path={}; {FIND_LISTED_ENTRY} \
         if [ -e \"$path\" ]; then exec cat -- \"$path\"; fi; \
         {missing} exit 1",
        targets::posix_quote(&path),
    );
    targets::locator_command(
        SshTrafficClass::Control,
        locator,
        vec!["sh".into(), "-c".into(), script],
    )
    .purpose("read the Mjolnir worker's exit record")
}

/// The reason a worker recorded for its exit, and when (epoch seconds), from
/// the output of [`worker_exit_record_command`]. A reserved record that says
/// `null` means the worker left no reason.
pub fn recorded_exit_reason(output: &[u8]) -> Option<(String, Option<u64>)> {
    read_worker_exit_record(output)
        .ok()
        .flatten()
        .map(|record| {
            let at = record.timestamp();
            (record.reason, at)
        })
}

pub fn read_worker_exit_record(output: &[u8]) -> Result<Option<WorkerExitRecord>> {
    serde_json::from_slice(output).context("decode the worker's exit record")
}

pub fn start_worker(
    owner: &crate::worker_lifecycle::WorkerPermit,
    executor: &impl CommandExecutor,
    locator: &targets::TargetLocator,
    worker_root: &str,
    github: &mj_core::config::GithubConfig,
) -> Result<()> {
    ensure!(
        targets::worker_root(locator, owner.session_id())? == worker_root,
        "worker owner does not cover the selected root"
    );
    let session = crate::database::read_durable_session_record(owner.session_id())?
        .context("session disappeared before worker launch admission")?;
    let target = session
        .target
        .as_ref()
        .context("worker has no durable placement")?;
    ensure!(
        backend_locator(target, &session, &mj_core::config::Config::load()?)? == *locator,
        "worker launch does not match its admitted placement"
    );
    crate::database::admit_environment_worker(owner.session_id(), target)?;
    // A Windows session has no `gh` rules and no git credential helper.
    if github.session_token_path.is_some() && super::windows::windows_host(locator).is_none() {
        let session = crate::database::read_durable_session_record(owner.session_id())?
            .context("session disappeared before installing its GitHub token")?;
        if !session.no_github_credentials {
            install_configured_session_github_token(github, executor, locator, worker_root)?;
        }
    }
    execute_checked(executor, start_worker_command(locator, worker_root))?;
    Ok(())
}

/// Every accepted boot is protected by the durable replacement state machine.
/// This includes provisioning and resume, not just automatic upgrades.
pub fn start_worker_durably(
    owner: &crate::worker_lifecycle::WorkerPermit,
    target: &mj_core::state::TargetLocator,
    executor: &impl CommandExecutor,
    locator: &targets::TargetLocator,
    worker_root: &str,
    github: &mj_core::config::GithubConfig,
) -> Result<()> {
    start_worker_durably_with_aws_profile(
        owner,
        target,
        executor,
        locator,
        worker_root,
        github,
        None,
    )
}

pub fn start_worker_durably_with_aws_profile(
    owner: &crate::worker_lifecycle::WorkerPermit,
    target: &mj_core::state::TargetLocator,
    executor: &impl CommandExecutor,
    locator: &targets::TargetLocator,
    worker_root: &str,
    github: &mj_core::config::GithubConfig,
    staged_aws_profile: Option<Option<&str>>,
) -> Result<()> {
    owner.verify_target(target)?;
    let id = owner.session_id();
    if let Some(intent) = crate::database::load_worker_restart(id)?
        && mj_core::state::worker_restart_machine::launch(
            crate::database::worker_restart_phase(id)?,
            intent.operation_id == owner.operation_id(),
            false,
        ) == mj_core::state::worker_restart_machine::Effect::ProbeDeadAndSettle
    {
        let output = probe_worker_liveness(executor, locator, id, worker_root)?;
        ensure!(
            output.status == 0 && String::from_utf8_lossy(&output.stdout).trim() == "dead",
            "another worker replacement is still booting"
        );
        owner.settle_dead_restart(target)?;
    }
    if mj_core::state::worker_restart_machine::launch(
        if crate::database::load_worker_restart(id)?.is_some() {
            crate::database::worker_restart_phase(id)?
        } else {
            None
        },
        true,
        false,
    ) == mj_core::state::worker_restart_machine::Effect::WriteIntent
    {
        owner.begin_restart(target, String::new())?;
    }
    let intent =
        crate::database::load_worker_restart(id)?.context("worker boot intent disappeared")?;
    ensure!(
        intent.operation_id == owner.operation_id(),
        "another worker replacement is still pending"
    );
    if mj_core::state::worker_restart_machine::launch(
        crate::database::worker_restart_phase(id)?,
        true,
        false,
    ) == mj_core::state::worker_restart_machine::Effect::AdvancePhase(
        crate::database::WorkerRestartPhase::Swapping,
    ) {
        crate::database::advance_worker_restart(
            id,
            owner.operation_id(),
            crate::database::WorkerRestartPhase::Swapping,
        )?;
    }
    ensure!(
        mj_core::state::worker_restart_machine::launch(
            crate::database::worker_restart_phase(id)?,
            true,
            false,
        ) == mj_core::state::worker_restart_machine::Effect::StartWorker,
        "worker replacement has already launched"
    );
    if let Some(profile) = staged_aws_profile {
        crate::database::record_worker_restart_aws_profile(id, owner.operation_id(), profile)?;
    }
    match mj_core::state::worker_restart_machine::before_start_worker() {
        mj_core::state::worker_restart_machine::Effect::AdvancePhase(phase) => {
            crate::database::advance_worker_restart(id, owner.operation_id(), phase)?;
        }
        _ => unreachable!("worker launch returned an unrelated effect"),
    }
    start_worker(owner, executor, locator, worker_root, github)
}

pub fn start_worker_command(locator: &targets::TargetLocator, worker_root: &str) -> CommandSpec {
    if let Some(ssh) = super::windows::windows_host(locator) {
        return targets::windows_worker_launch_command(ssh, worker_root);
    }
    let binary = format!("{worker_root}/hel");
    let config = format!("{worker_root}/launch.json");
    // A launch attempt cannot touch the incumbent's diagnostics or socket.
    // The worker installs worker.log only after claiming worker.lock.
    let attempt_log = format!(
        "hel_launch_log=$(mktemp {}/worker-launch.XXXXXXXX) || exit $?; ",
        targets::posix_quote(worker_root),
    );
    let worker = targets::join_remote_command(&[
        binary,
        "worker".into(),
        "run".into(),
        "--root".into(),
        worker_root.into(),
        "--config".into(),
        config,
    ]);
    if let Some(endpoint) = locator.container_endpoint() {
        // Even a loader failure is retained in the attempt-specific log.
        let script = format!("{attempt_log}exec {worker} >\"$hel_launch_log\" 2>&1");
        endpoint.host_command(
            SshTrafficClass::Control,
            targets::engine_command(
                endpoint.engine,
                [
                    "exec",
                    "--detach",
                    endpoint.container_id,
                    "sh",
                    "-c",
                    &script,
                ],
            ),
        )
    } else {
        let script = format!("{attempt_log}nohup {worker} >\"$hel_launch_log\" 2>&1 </dev/null &");
        let mut spec = targets::locator_command(
            SshTrafficClass::Control,
            locator,
            vec!["sh".into(), "-c".into(), script],
        );
        // A local worker outlives the launch shell and inherits its process group.
        spec.detaches = matches!(locator, targets::TargetLocator::LocalBare { .. });
        spec
    }
    .purpose("start detached Mjolnir worker")
    // Everything before this moves data into the target and reports as Sync.
    // Start begins here, with the daemon launch.
    .stage(ProvisionStage::Starting)
}

/// Enrich an opaque handshake failure by running the installed worker binary
/// directly in the target. This surfaces loader errors (for example a
/// glibc-linked worker inside an older-glibc container) that a detached start
/// swallows.
pub fn worker_probe_diagnosis(
    executor: &impl CommandExecutor,
    locator: &targets::TargetLocator,
    worker_root: &str,
    error: anyhow::Error,
) -> anyhow::Error {
    let error = match worker_binary_probe_failure(executor, locator, worker_root) {
        Some(failure) => error.context(failure),
        None => error,
    };
    match diagnose_worker_read_only(executor, locator, worker_root) {
        Ok(probe) => {
            let diagnostic = probe.to_string();
            if let Some(failure) = probe.exit.and_then(|exit| exit.harness_startup_failure) {
                // The worker may have died after accepting the initial relay
                // connection. Keep the probe text for diagnosis, and put the
                // failure it recorded, untouched, outermost: its message and
                // kind are what callers classify, and the exit reason around
                // it can say something else.
                error.context(diagnostic).context(failure)
            } else {
                error.context(diagnostic)
            }
        }
        Err(probe_error) => {
            error.context(format!("the worker could not be probed: {probe_error:#}"))
        }
    }
}

pub fn worker_binary_probe_failure(
    executor: &impl CommandExecutor,
    locator: &targets::TargetLocator,
    worker_root: &str,
) -> Option<String> {
    let (binary, command) = match super::windows::windows_host(locator) {
        Some(ssh) => {
            let binary = targets::windows_worker_binary(worker_root);
            let command = targets::ssh_windows_direct_command_in_home(
                SshTrafficClass::Control,
                ssh,
                &[binary.clone(), "--version".to_owned()],
            );
            (binary, command)
        }
        None => {
            let binary = format!("{worker_root}/hel");
            let command = targets::locator_command(
                SshTrafficClass::Control,
                locator,
                vec![binary.clone(), "--version".into()],
            );
            (binary, command)
        }
    };
    let command = command.purpose("probe installed worker binary");
    match executor.execute(&command) {
        Ok(output) if output.status == 0 => None,
        Ok(output) => {
            let stderr = String::from_utf8_lossy(&output.stderr);
            let stdout = String::from_utf8_lossy(&output.stdout);
            let detail = if !stderr.trim().is_empty() {
                stderr.trim()
            } else if !stdout.trim().is_empty() {
                stdout.trim()
            } else {
                "the process exited unsuccessfully without output"
            };
            Some(format!(
                "worker binary {binary} fails to run in the target: {detail}; \
                 if this is a loader/glibc error, provide a musl worker \
                 (cargo build --release --target <arch>-unknown-linux-musl \
                  -p brokk-mj-worker --bin mj-worker, \
                 or set MJ_WORKER_BINARY/MJ_WORKER_DIR)"
            ))
        }
        Err(probe_error) => Some(format!("worker probe failed: {probe_error:#}")),
    }
}

/// What one probe of a starting or dead worker found.
///
/// The probe script prints exactly this document: the worker's own startup and
/// exit records, inserted unchanged, and the live processes for its root. All
/// three facts come from one command, because on a container or SSH target
/// every probe costs a round trip.
#[derive(Debug, Clone, PartialEq, Eq, serde::Deserialize)]
pub struct WorkerProbe {
    /// `worker-startup.json`, when the worker wrote one.
    pub startup: Option<WorkerStartupRecord>,
    /// `worker-exit.json`: the worker recorded its own death.
    pub exit: Option<WorkerExitRecord>,
    /// Live worker processes for this root, the recorded one first.
    pub pids: Vec<u32>,
}

#[derive(Debug, Clone, PartialEq, Eq, serde::Deserialize)]
pub struct WorkerStartupRecord {
    /// The latest step the worker reached.
    pub step: String,
    /// Ordered startup history; older workers recorded only the latest step.
    #[serde(default)]
    pub steps: Vec<WorkerStartupStep>,
}

#[derive(Debug, Clone, PartialEq, Eq, serde::Deserialize)]
pub struct WorkerStartupStep {
    pub step: String,
}

impl WorkerStartupRecord {
    fn reached(&self, step: &str) -> bool {
        self.step == step || self.steps.iter().any(|entry| entry.step == step)
    }
}

#[derive(Debug, Clone, PartialEq, Eq, serde::Deserialize)]
pub struct WorkerExitRecord {
    pub reason: String,
    /// A sentence the worker wrote for whoever asked, when it stopped on a
    /// precondition the caller can fix rather than on an internal failure.
    #[serde(default)]
    pub refusal: Option<String>,
    /// When the worker stopped, as RFC 3339.
    #[serde(default)]
    pub at: Option<String>,
    #[serde(default)]
    pub harness_startup_failure: Option<mj_core::relay::WorkerHarnessStartupFailure>,
}

impl WorkerExitRecord {
    pub fn timestamp(&self) -> Option<u64> {
        self.at
            .as_deref()
            .and_then(|at| chrono::DateTime::parse_from_rfc3339(at).ok())
            .and_then(|at| u64::try_from(at.timestamp()).ok())
    }

    /// The marked failure of a harness that could not open its session, which
    /// starting the same harness again would only repeat.
    ///
    /// A harness that failed to open for lack of space is a disk-full exit
    /// instead: the storage owner restarts it once space returns, and the same
    /// record still holds the marker then. That is judged by the failure's own
    /// cause, because `reason` also carries the bridge's stderr, which can
    /// mention an earlier, unrelated full disk.
    pub fn harness_failed_to_open(&self) -> Option<&mj_core::relay::WorkerHarnessStartupFailure> {
        self.harness_startup_failure
            .as_ref()
            .filter(|failure| !mj_core::targets::storage::reports_no_space(&failure.message))
    }
}

impl WorkerProbe {
    pub fn accepting(&self) -> bool {
        self.startup
            .as_ref()
            .is_some_and(|record| record.reached("serving"))
    }

    pub fn reached_socket(&self) -> bool {
        self.startup
            .as_ref()
            .is_some_and(|record| record.reached("bind-socket") || record.reached("serving"))
    }

    pub fn alive(&self) -> bool {
        !self.pids.is_empty()
    }

    pub fn step(&self) -> Option<&str> {
        self.startup.as_ref().map(|record| record.step.as_str())
    }
}

/// One sentence naming what the worker did: its recorded exit reason, or
/// whether it is running and the step it last reached.
impl std::fmt::Display for WorkerProbe {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        if let Some(exit) = &self.exit {
            return write!(formatter, "the worker exited: {}", exit.reason);
        }
        match (self.alive(), self.step()) {
            (true, Some(step)) => write!(
                formatter,
                "the worker is running; its last startup step was {step:?}"
            ),
            (true, None) => write!(
                formatter,
                "the worker is running and recorded no startup step"
            ),
            (false, Some(step)) => write!(
                formatter,
                "the worker process is gone; it reached the startup step {step:?} \
                 and left no exit record"
            ),
            (false, None) => write!(
                formatter,
                "the worker process is gone and recorded no startup step"
            ),
        }
    }
}

/// Read the worker's startup record, exit record and live processes from the
/// target. The process state distinguishes a worker that died early from one
/// that is still running but never accepted a relay connection, so it must be
/// read before the caller stops the worker.
///
/// A target that cannot be asked, or a record that does not parse, is an
/// error: the caller must not mistake it for a worker with nothing to report.
///
/// For decisions (the readiness wait). The probe reads the lock holder through
/// the control worker, so like every command that embeds it, it is a
/// [`targets::WorkerControlPlan`] and installs that worker first. A diagnosis
/// that only reports uses [`diagnose_worker_read_only`].
pub fn probe_worker(
    executor: &impl CommandExecutor,
    locator: &targets::TargetLocator,
    session_id: &str,
    worker_root: &str,
) -> Result<WorkerProbe> {
    let output = targets::WorkerControlPlan::new(
        "probe worker state",
        vec![worker_probe_command(locator, worker_root)],
        locator,
        session_id,
    )?
    .execute(executor, &ControlWorker)
    .context("the worker probe failed")?
    .pop()
    .context("the worker probe produced no output")?;
    parse_worker_probe(&output)
}

/// [`probe_worker`] for a diagnosis that only reports: it never installs and
/// never waits on the worker store. When nothing in the root serves the probe,
/// the diagnosis says so as its finding.
pub fn diagnose_worker_read_only(
    executor: &impl CommandExecutor,
    locator: &targets::TargetLocator,
    worker_root: &str,
) -> Result<WorkerProbe> {
    let command = worker_probe_command(locator, worker_root).unstaged_command();
    let output = executor.execute(&command)?;
    ensure!(
        output.status != targets::WORKER_CONTROL_UNSTAGED_STATUS,
        "{}",
        String::from_utf8_lossy(&output.stderr).trim()
    );
    ensure!(
        output.status == 0,
        "the worker probe exited with status {}: {}",
        output.status,
        String::from_utf8_lossy(&output.stderr).trim()
    );
    parse_worker_probe(&output)
}

fn worker_probe_command(
    locator: &targets::TargetLocator,
    worker_root: &str,
) -> targets::ControlCommand {
    if let Some(ssh) = super::windows::windows_host(locator) {
        return targets::windows_worker_probe_command(ssh, worker_root).into();
    }
    worker_probe_script(worker_root).into_command(|script| {
        targets::locator_command(
            SshTrafficClass::Control,
            locator,
            vec!["sh".into(), "-c".into(), script],
        )
        .purpose("probe worker state")
    })
}

fn parse_worker_probe(output: &mj_core::targets::CommandOutput) -> Result<WorkerProbe> {
    serde_json::from_slice(&output.stdout).with_context(|| {
        format!(
            "read the worker probe: {}",
            String::from_utf8_lossy(&output.stdout).trim()
        )
    })
}

/// The shell half of [`probe_worker`] and [`diagnose_worker_read_only`]. The records are JSON the worker wrote,
/// so they are inserted as they are; everything else it prints is a number.
/// The live pid is the holder of the worker lock, the same fact the liveness
/// probe reports.
fn worker_probe_script(worker_root: &str) -> targets::ControlScript {
    targets::worker_daemon_holder_script(worker_root).map_script(|holder| {
        format!(
            r#"hel_root={root}
hel_record() {{
    if [ -s "$1" ]; then cat "$1"; else printf null; fi
}}
printf '{{"startup":'
hel_record "$hel_root/{startup_file}"
printf ',"exit":'
hel_record "$hel_root/{exit_file}"
printf ',"pids":['
{holder}
printf ']}}\n'
"#,
            root = targets::posix_quote(worker_root),
            startup_file = mj_core::relay::WORKER_STARTUP_FILE,
            exit_file = mj_core::relay::WORKER_EXIT_FILE,
        )
    })
}

/// A failure on one line, for a session's error field: the first line of each
/// cause. A worker's exit reason can carry its bridge's stderr after the first
/// line; the caller logs the full chain.
pub fn failure_line(error: &anyhow::Error) -> String {
    error
        .chain()
        .map(|cause| {
            cause
                .to_string()
                .lines()
                .next()
                .unwrap_or_default()
                .trim()
                .to_owned()
        })
        .filter(|line| !line.is_empty())
        .collect::<Vec<_>>()
        .join(": ")
}

#[cfg(test)]
mod probe_tests {
    use super::*;

    #[test]
    fn worker_binary_probe_finds_each_durable_relay_artifact() {
        let root = tempfile::tempdir().unwrap();
        let locator = targets::TargetLocator::LocalBare {
            worker_root: root.path().to_string_lossy().into_owned(),
        };
        for name in mj_core::relay::RELAY_ROOT_DURABLE_ARTIFACTS {
            let path = root.path().join(name);
            std::fs::write(&path, b"state").unwrap();
            let command = worker_recovery_command(&locator, &root.path().to_string_lossy());
            let output = std::process::Command::new(&command.program)
                .args(&command.args)
                .output()
                .unwrap();
            assert!(output.status.success(), "{name}");
            assert_eq!(
                String::from_utf8_lossy(&output.stdout).trim(),
                "recoverable",
                "{name}"
            );
            std::fs::remove_file(path).unwrap();
        }
    }

    /// R8-2 (cli/048): a resume whose worker exited stored the whole probe
    /// as the session's error, 96 lines long. The error keeps one line: the
    /// reason the worker recorded, then the rest of the chain.
    // Hard-won: 2fd45e3c62e5: a failed resume stored the 96-line worker probe instead of a one-line cause.
    #[test]
    fn a_failure_carrying_a_worker_exit_is_one_line_naming_the_workers_reason() {
        let probe = WorkerProbe {
            startup: Some(WorkerStartupRecord {
                step: "acp-initialized".into(),
                steps: vec![],
            }),
            exit: Some(WorkerExitRecord {
                reason: "select required ACP execution mode auto: Cannot set permission mode \
                         to auto: auto mode unavailable for this model\n\
                         ACP bridge stderr:\n[session/create] phase=register durationMs=1"
                    .into(),
                refusal: None,
                at: None,
                harness_startup_failure: None,
            }),
            pids: vec![],
        };
        let error = anyhow::Error::new(std::io::Error::from(std::io::ErrorKind::BrokenPipe))
            .context("write relay history_requests request")
            .context(probe.to_string());

        assert_eq!(
            failure_line(&error),
            "the worker exited: select required ACP execution mode auto: Cannot set \
             permission mode to auto: auto mode unavailable for this model: write relay \
             history_requests request: broken pipe"
        );
    }
}
