use super::*;
use mj_core::targets::SshTrafficClass;

pub(in crate::controller) async fn wait_for_relay_closed(
    relay: &mut StandaloneSession,
) -> Result<()> {
    let deadline = tokio::time::Instant::now() + std::time::Duration::from_secs(30);
    loop {
        if relay.sync().await?.operational.execution == RelayExecutionState::Closed {
            return Ok(());
        }
        if tokio::time::Instant::now() >= deadline {
            bail!("ACP runtime did not close within 30 seconds");
        }
        tokio::time::sleep(std::time::Duration::from_millis(100)).await;
    }
}

/// Hand ACP dispatch back as soon as target-owned state is sealed.
///
/// Proving the barrier first moves the workspace-consistency proof ahead of the
/// release: the same barrier still holding the same ready cursor means nothing
/// the harness could write reached the workspace while the stage was captured.
/// The recovery floor stays put, because nothing yet proves the archive reached
/// the controller's disk.
///
/// A worker that does not understand the release keeps its barrier, and the
/// caller falls back to ending it only after the archive is installed. That is
/// slower, not wrong, so it is not a checkpoint failure.
pub(super) async fn release_checkpoint_after_capture(
    relay: &mut ControllerRelayLease,
    session_id: &str,
    barrier_command_id: &str,
    cursor: &RelayCursor,
    harness: HarnessKind,
) -> Result<CheckpointCompletion> {
    relay
        .sync_snapshot()
        .await
        .and_then(|snapshot| {
            validate_automatic_checkpoint_barrier_snapshot(
                &snapshot,
                barrier_command_id,
                cursor,
                harness,
            )
        })
        .context("checkpoint barrier changed while capturing target state")?;
    match relay
        .submit(
            new_command_id("checkpoint-release")?,
            RelayCommand::ReleaseCheckpoint {
                barrier_command_id: barrier_command_id.to_owned(),
            },
        )
        .await
    {
        Ok(_) => Ok(CheckpointCompletion::ReleasedAfterCapture),
        Err(error) => {
            tracing::debug!(
                session_id,
                "relay kept the checkpoint barrier through the transfer: {error:#}"
            );
            Ok(CheckpointCompletion::HeldBarrier)
        }
    }
}

const REPORT_OMISSION_NOTICE_PREFIX: &str = "This checkpoint left out ";

/// Tell the reader when a checkpoint left sub-agent reports out. A notice is
/// never worth failing a checkpoint over, so a failure is only logged.
pub(super) async fn record_checkpoint_report_notice(
    relay: &mut ControllerRelayLease,
    session_id: &str,
    captured: &CapturedCheckpoint,
) {
    if let Err(error) = submit_checkpoint_report_notice(relay, captured).await {
        tracing::warn!(
            session_id,
            error = format!("{error:#}"),
            "could not record the checkpoint report notice"
        );
    }
}

/// The relay transcript owns de-duplication, so it survives daemon replacement.
/// Only the snapshot's window is searched: in a long session the same notice
/// may appear again, which costs less than loading the whole history on every
/// checkpoint. The caller holds the session lifecycle owner and its relay lease.
pub(super) async fn submit_checkpoint_report_notice(
    relay: &mut ControllerRelayLease,
    captured: &CapturedCheckpoint,
) -> Result<()> {
    let snapshot = relay.sync_snapshot().await?;
    let previous = snapshot
        .materialized
        .transcript
        .iter()
        .rev()
        .find_map(|item| {
            let mj_core::transcript::TranscriptBody::System { text } = &item.body else {
                return None;
            };
            text.strip_prefix(REPORT_OMISSION_NOTICE_PREFIX)?
                .split_whitespace()
                .next()?
                .parse::<u64>()
                .ok()
        });
    let omitted = &captured.omitted_reports;
    if previous == Some(omitted.files) || (previous.is_none() && omitted.files == 0) {
        return Ok(());
    }
    let text = if omitted.files == 0 {
        format!(
            "{REPORT_OMISSION_NOTICE_PREFIX}0 sub-agent report files; all reports fit within the checkpoint limit."
        )
    } else {
        let largest = omitted
            .largest_directories
            .iter()
            .map(|directory| {
                format!(
                    "{} ({})",
                    directory.child_id,
                    checkpoint_report_size(directory.bytes)
                )
            })
            .collect::<Vec<_>>()
            .join(", ");
        let mut text = format!(
            "{REPORT_OMISSION_NOTICE_PREFIX}{} sub-agent report files ({}) because reports are limited to {} per checkpoint. A restore on another machine will not have them.",
            omitted.files,
            checkpoint_report_size(omitted.bytes),
            checkpoint_report_size(mj_core::subagent::MAX_CHECKPOINT_REPORT_BYTES),
        );
        if !largest.is_empty() {
            text.push_str(&format!(" Largest report directories: {largest}."));
        }
        text
    };
    relay
        .submit(
            new_command_id("checkpoint-report-notice")?,
            RelayCommand::RecordNotice { text },
        )
        .await?;
    Ok(())
}

fn checkpoint_report_size(bytes: u64) -> String {
    if bytes >= 1024 * 1024 * 1024 {
        format!("{:.1} GiB", bytes as f64 / (1024.0 * 1024.0 * 1024.0))
    } else if bytes >= 1024 * 1024 {
        format!("{:.0} MiB", bytes as f64 / (1024.0 * 1024.0))
    } else {
        format!("{bytes} bytes")
    }
}

/// Prefer Rust's final error over preceding diagnostics from older workers.
fn checkpoint_failure_summary(stderr: &str) -> String {
    if let Some((_, error)) = stderr
        .rsplit_once("\nError: ")
        .or_else(|| stderr.strip_prefix("Error: ").map(|error| ("", error)))
    {
        return error
            .lines()
            .map(str::trim)
            .filter(|line| !line.is_empty() && *line != "Caused by:")
            .collect::<Vec<_>>()
            .join(": ");
    }
    stderr
        .lines()
        .rev()
        .map(str::trim)
        .find(|line| !line.is_empty() && !line.starts_with("sub-agent reports exceed the "))
        .unwrap_or("target exited without reporting its error")
        .to_owned()
}

/// Run one checkpoint command on the target with its spec streamed over stdin.
///
/// When the installed worker is older than this controller and cannot read the
/// spec, its `mj` is replaced with the controller's binary once and the command
/// is retried. `worker_binary` names that binary; `None` resolves the one this
/// controller would install.
pub(super) fn run_checkpoint_staging_command<T: serde::Serialize + Sync>(
    executor: &impl CommandExecutor,
    locator: &targets::TargetLocator,
    session_id: &str,
    spec: &T,
    command: fn(&targets::TargetLocator, &str) -> Result<CommandSpec>,
    operation: &str,
    worker_binary: Option<&Path>,
) -> Result<CommandOutput> {
    // The archive's size is known only once the worker has captured it.
    crate::target_storage::ensure_room(
        locator,
        &targets::worker_root(locator, session_id)?,
        0,
        operation,
    )?;
    let mut replaced_worker = false;
    loop {
        let command = command(locator, session_id)?;
        let output = send_spec_streamed(executor, &command, spec, operation)?;
        if output.status == 0 {
            return Ok(output);
        }
        if output.status == mj_checkpoint::archive::EXPORT_REFUSED_EXIT_CODE {
            return Err(mj_core::refusal::Refusal::precondition(
                String::from_utf8_lossy(&output.stdout).trim(),
            )
            .into());
        }
        let failure = String::from_utf8_lossy(&output.stderr).into_owned();
        if staging_protocol_unsupported(&failure)
            && replace_stale_export_worker(
                executor,
                locator,
                session_id,
                worker_binary,
                &failure,
                &mut replaced_worker,
            )?
        {
            continue;
        }
        let summary = checkpoint_failure_summary(&failure);
        tracing::warn!(session_id, operation, status = output.status, stderr = %failure,
            stdout = %String::from_utf8_lossy(&output.stdout), "checkpoint target command failed");
        let error = anyhow::anyhow!(
            "{operation} failed with status {}: {summary}",
            output.status
        );
        // The export's stderr can name paths, so it stays in the daemon log.
        // This one failure has a reason the caller can act on (R4-5).
        if failure.contains(NO_SESSION_ARTIFACTS) {
            return Err(error.context(mj_core::refusal::Refusal::precondition(
                "the agent has saved no conversation for this session although it was sent a \
                 prompt, so there is nothing to checkpoint; run a turn that succeeds and try \
                 again, or destroy the session with mj destroy",
            )));
        }
        return Err(error);
    }
}

/// Bytes of spec JSON handed to the command at a time.
const SPEC_STREAM_CHUNK_BYTES: usize = 64 * 1024;
/// Chunks the serializer may run ahead of the command. A full queue blocks the
/// serializer until the command reads, so the spec is never buffered whole.
const SPEC_STREAM_QUEUE_CHUNKS: usize = 4;

/// Run `command` with `spec` as its JSON stdin, serializing while the command
/// reads. The spec carries the whole conversation, and a `Vec<u8>` of it would
/// sit beside the snapshot it came from.
pub(in crate::controller) fn send_spec_streamed<T: serde::Serialize + Sync>(
    executor: &impl CommandExecutor,
    command: &CommandSpec,
    spec: &T,
    operation: &str,
) -> Result<CommandOutput> {
    let (output, serialized) = std::thread::scope(|scope| {
        let (sender, receiver) = std::sync::mpsc::sync_channel(SPEC_STREAM_QUEUE_CHUNKS);
        let serializer = scope.spawn(move || {
            let mut writer = ChunkWriter {
                chunk: Vec::with_capacity(SPEC_STREAM_CHUNK_BYTES),
                sender,
            };
            let result = serde_json::to_writer(&mut writer, spec);
            match result {
                // The command stopped reading, so its own result says why.
                Err(error) if error.io_error_kind() == Some(std::io::ErrorKind::BrokenPipe) => {
                    Ok(())
                }
                Err(error) => {
                    // The command must not see a truncated spec as a whole one.
                    let _ = writer
                        .sender
                        .send(Err(std::io::Error::other(error.to_string())));
                    Err(error)
                }
                Ok(()) => {
                    let _ = writer.send_chunk();
                    Ok(())
                }
            }
        });
        let mut reader = ChunkReader {
            current: std::io::Cursor::new(Vec::new()),
            receiver,
        };
        let output = executor.execute_with_stdin(command, &mut reader);
        // The serializer blocks on a full queue until this side is gone.
        drop(reader);
        let serialized = match serializer.join() {
            Ok(result) => result,
            Err(panic) => std::panic::resume_unwind(panic),
        };
        (output, serialized)
    });
    serialized.with_context(|| format!("serialize {operation} spec"))?;
    output
}

struct ChunkWriter {
    chunk: Vec<u8>,
    sender: std::sync::mpsc::SyncSender<std::io::Result<Vec<u8>>>,
}

impl ChunkWriter {
    fn send_chunk(&mut self) -> std::io::Result<()> {
        if self.chunk.is_empty() {
            return Ok(());
        }
        let chunk = std::mem::replace(&mut self.chunk, Vec::with_capacity(SPEC_STREAM_CHUNK_BYTES));
        self.sender
            .send(Ok(chunk))
            .map_err(|_| std::io::ErrorKind::BrokenPipe.into())
    }
}

impl std::io::Write for ChunkWriter {
    fn write(&mut self, data: &[u8]) -> std::io::Result<usize> {
        // serde_json writes a long unescaped string in one call; accept only
        // what fits so no chunk grows past the bound (`write_all` loops).
        let taken = data.len().min(SPEC_STREAM_CHUNK_BYTES - self.chunk.len());
        self.chunk.extend_from_slice(&data[..taken]);
        if self.chunk.len() >= SPEC_STREAM_CHUNK_BYTES {
            self.send_chunk()?;
        }
        Ok(taken)
    }

    fn flush(&mut self) -> std::io::Result<()> {
        Ok(())
    }
}

struct ChunkReader {
    current: std::io::Cursor<Vec<u8>>,
    receiver: std::sync::mpsc::Receiver<std::io::Result<Vec<u8>>>,
}

impl std::io::Read for ChunkReader {
    fn read(&mut self, buffer: &mut [u8]) -> std::io::Result<usize> {
        loop {
            let read = self.current.read(buffer)?;
            if read > 0 || buffer.is_empty() {
                return Ok(read);
            }
            match self.receiver.recv() {
                Ok(chunk) => self.current = std::io::Cursor::new(chunk?),
                // The serializer finished and dropped its sender.
                Err(_) => return Ok(0),
            }
        }
    }
}

/// When the installed worker cannot execute this export protocol, replace its
/// `mj` with the controller's current binary and tell the caller to retry. The
/// live daemon keeps the previous inode; only the next `export-checkpoint`
/// process changes.
pub(super) fn replace_stale_export_worker(
    executor: &impl CommandExecutor,
    locator: &targets::TargetLocator,
    session_id: &str,
    worker_binary: Option<&Path>,
    failure: &str,
    replaced_worker: &mut bool,
) -> Result<bool> {
    if *replaced_worker || !staging_protocol_unsupported(failure) {
        return Ok(false);
    }
    tracing::debug!(
        session_id,
        "target worker does not support this checkpoint export protocol; replacing the installed Mjolnir binary and retrying"
    );
    let worker = match worker_binary {
        Some(path) => crate::controller::worker_binary::WorkerInstall::Host(path.to_owned()),
        None => crate::controller::worker_binary::WorkerInstall::for_target(locator, executor)?,
    };
    crate::controller::worker_binary::replace_installed_worker_binary(
        executor, locator, session_id, &worker,
    )?;
    *replaced_worker = true;
    Ok(true)
}

/// Whether an export failure says the target's worker cannot deserialize this
/// spec. `CheckpointExportSpec` and its nested canonical snapshot use
/// `deny_unknown_fields`, so a controller that gained a field such as
/// `terminal_refs` cannot pause a session whose installed `mj` predates it.
pub(super) fn export_spec_schema_unsupported(failure: &str) -> bool {
    failure.contains("parse checkpoint")
        && (failure.contains("unknown field") || failure.contains("unknown variant"))
}

pub(super) fn export_protocol_unsupported(failure: &str) -> bool {
    export_spec_schema_unsupported(failure)
        || failure.contains("unsupported checkpoint export protocol version")
}

pub(super) fn staging_protocol_unsupported(failure: &str) -> bool {
    export_protocol_unsupported(failure)
        || failure.contains("unsupported checkpoint staging protocol version")
        || failure.contains("unrecognized subcommand")
        || failure.contains("unexpected argument")
}

pub(in crate::controller) fn upload_checkpoint_spec(
    executor: &impl CommandExecutor,
    locator: &targets::TargetLocator,
    session_id: &str,
    local: &Path,
    remote: &str,
) -> Result<()> {
    crate::target_storage::ensure_room_for(
        locator,
        [remote],
        || {
            Ok(std::fs::metadata(local)
                .with_context(|| format!("measure {}", local.display()))?
                .len())
        },
        "upload the checkpoint",
    )?;
    match locator {
        targets::TargetLocator::LocalBare { .. } => {
            std::fs::copy(local, remote)
                .with_context(|| format!("copy checkpoint specification to {remote}"))?;
            Ok(())
        }
        targets::TargetLocator::LocalPodman { container_id, .. } => execute_checked(
            executor,
            CommandSpec::new(
                "podman",
                [
                    "cp".into(),
                    local.to_string_lossy().into_owned(),
                    format!("{container_id}:{remote}"),
                ],
            )
            .purpose("upload checkpoint specification"),
        )
        .map(|_| ()),
        targets::TargetLocator::LocalDocker { container_id, .. } => execute_checked(
            executor,
            CommandSpec::new(
                "docker",
                [
                    "cp".into(),
                    local.to_string_lossy().into_owned(),
                    format!("{container_id}:{remote}"),
                ],
            )
            .purpose("upload checkpoint specification"),
        )
        .map(|_| ()),
        targets::TargetLocator::AppleContainer { container_id, .. } => execute_checked(
            executor,
            CommandSpec::new(
                "container",
                [
                    "cp".into(),
                    local.to_string_lossy().into_owned(),
                    format!("{container_id}:{remote}"),
                ],
            )
            .purpose("upload checkpoint specification"),
        )
        .map(|_| ()),
        targets::TargetLocator::SshHostBare { ssh, .. } => {
            ensure!(
                !remote.chars().any(char::is_control),
                "invalid host-bare checkpoint path"
            );
            let mut command =
                crate::targets::scp_upload(ssh, local, &targets::posix_quote(remote), false);
            command.args.insert(0, "-O".into());
            execute_checked(executor, command.purpose("upload checkpoint specification"))
                .map(|_| ())
        }
        targets::TargetLocator::AwsEc2 { ssh, .. }
        | targets::TargetLocator::SshBare { ssh, .. } => execute_checked(
            executor,
            crate::targets::scp_upload(ssh, local, remote, false)
                .purpose("upload checkpoint specification"),
        )
        .map(|_| ()),
        targets::TargetLocator::SshPodman {
            ssh, container_id, ..
        }
        | targets::TargetLocator::SshDocker {
            ssh, container_id, ..
        }
        | targets::TargetLocator::SshAppleContainer {
            ssh, container_id, ..
        }
        | targets::TargetLocator::SshNitro {
            ssh, container_id, ..
        } => {
            let engine = locator
                .container_engine()
                .expect("matched a remote container target");
            let staging = format!(
                "{}/{session_id}-checkpoint.json",
                targets::REMOTE_UPLOAD_STAGING
            );
            execute_checked(
                executor,
                crate::targets::ssh_command(
                    SshTrafficClass::Control,
                    ssh,
                    ["mkdir", "-p", targets::REMOTE_UPLOAD_STAGING],
                )
                .purpose("create remote checkpoint staging"),
            )?;
            execute_checked(
                executor,
                crate::targets::scp_upload(ssh, local, &staging, false)
                    .purpose("upload remote container checkpoint specification"),
            )?;
            execute_checked(
                executor,
                crate::targets::ssh_engine_command(
                    SshTrafficClass::Bulk,
                    ssh,
                    engine,
                    ["cp", &staging, &format!("{container_id}:{remote}")],
                )
                .purpose("install remote container checkpoint specification"),
            )?;
            execute_checked(
                executor,
                crate::targets::ssh_command(
                    SshTrafficClass::Control,
                    ssh,
                    ["rm", "-f", "--", &staging],
                )
                .purpose("remove remote checkpoint staging"),
            )?;
            Ok(())
        }
    }?;
    Ok(())
}

/// The artifact a latched checkpoint may keep instead of exporting a new one,
/// or `None` when a full export has to run.
///
/// Every relay command is journalled, checkpoint plumbing included, so the
/// event frontier always moves between two checkpoints. Session content is
/// what decides whether the installed archive still represents the session.
/// Every reason to decline is reported; none of them fails the checkpoint.
pub(super) fn reusable_installed_checkpoint(
    session_id: &str,
    installed: Option<&CheckpointMetadata>,
    native_session_id: &str,
    latched_ordinal: u64,
    latched_session: &CanonicalSessionSnapshot,
) -> Option<CheckpointArtifact> {
    let installed = installed?;
    if installed.event_frontier > latched_ordinal {
        tracing::warn!(
            session_id,
            installed_frontier = installed.event_frontier,
            latched_ordinal,
            "installed checkpoint is ahead of the latched cursor; exporting a fresh archive"
        );
        return None;
    }
    let verified = match verify_archive_streaming(&installed.archive_path) {
        Ok(verified) => verified,
        Err(error) => {
            tracing::warn!(
                session_id,
                path = %installed.archive_path.display(),
                "installed checkpoint could not be verified for reuse: {error:#}"
            );
            return None;
        }
    };
    if verified.archive_sha256 != installed.sha256
        || verified.manifest.session.id != session_id
        || verified.canonical_session.event_frontier != installed.event_frontier
    {
        tracing::warn!(
            session_id,
            path = %installed.archive_path.display(),
            "installed checkpoint no longer matches its controller metadata; exporting a fresh archive"
        );
        return None;
    }
    if !verified.canonical_session.content_matches(latched_session) {
        tracing::info!(
            session_id,
            archive_frontier = verified.canonical_session.event_frontier,
            latched_ordinal,
            "session content changed since the installed checkpoint; exporting a fresh archive"
        );
        return None;
    }
    tracing::info!(
        session_id,
        archive_frontier = verified.canonical_session.event_frontier,
        latched_ordinal,
        "reusing the installed checkpoint archive; only relay bookkeeping moved"
    );
    Some(CheckpointArtifact {
        metadata: installed.clone(),
        native_session_id: native_session_id.to_owned(),
        event_frontier_digest: verified.canonical_session.event_frontier_digest,
        on_source_target: false,
        manifest: Some(verified.manifest),
        captured_queue: Some((
            verified.canonical_session.queued_prompts,
            verified.canonical_session.mailbox,
            verified.canonical_session.uncertain_steering,
        )),
    })
}

pub(in crate::controller) fn verify_installed_checkpoint_gate(
    session_id: &str,
    checkpoint: &CheckpointMetadata,
) -> Result<()> {
    let sha256 = checkpoint_sha256(&checkpoint.archive_path).with_context(|| {
        format!(
            "hash installed checkpoint {} before target cleanup",
            checkpoint.archive_path.display()
        )
    })?;
    ensure!(
        sha256 == checkpoint.sha256,
        "refusing target cleanup for session {session_id}: installed checkpoint SHA changed"
    );
    Ok(())
}

/// Release the projection history the new checkpoint covers.
///
/// Retention spills the original tool bodies before replacing them with inline
/// summaries. A failed spill leaves the saved checkpoint usable.
pub(in crate::controller) fn release_projection_behind_checkpoint(
    session_id: &str,
    current: &CheckpointMetadata,
) {
    match crate::database::compact_materialized_transcript_all_through(
        session_id,
        current.event_frontier,
    ) {
        Ok(retention) if retention.items == 0 => {}
        Ok(retention) => tracing::info!(
            session_id,
            items = retention.items,
            bytes = retention.bytes,
            remaining = retention.remaining,
            event_frontier = current.event_frontier,
            "released projection history the checkpoint covers"
        ),
        Err(error) => tracing::warn!(
            session_id,
            "checkpoint was saved, but the projection history it covers could not be released: {error:#}"
        ),
    }
}

pub(in crate::controller) fn prune_replaced_checkpoint(
    previous: Option<&CheckpointMetadata>,
    current: &CheckpointMetadata,
) {
    let Some(previous) = previous.filter(|old| old.archive_path != current.archive_path) else {
        return;
    };
    match crate::database::move_checkpoint_is_retained(&previous.archive_path) {
        Ok(true) => return,
        Ok(false) => {}
        Err(error) => {
            tracing::warn!(%error, "could not check move retention; keeping superseded checkpoint");
            return;
        }
    }
    if let Err(error) = std::fs::remove_file(&previous.archive_path)
        && error.kind() != std::io::ErrorKind::NotFound
    {
        tracing::warn!(
            path = %previous.archive_path.display(),
            "could not remove superseded recovery copy: {error}"
        );
    }
    reap_finished_move_intents();
}

/// Release the durable rows of finished moves whose checkpoint has gone.
///
/// Called where an archive stops being retained: after a superseded archive is
/// pruned, and in the startup archive reconciliation. Like the prune itself this
/// is housekeeping, so a failure is logged rather than returned.
pub(in crate::controller) fn reap_finished_move_intents() {
    match crate::database::reap_finished_move_intents() {
        Ok(0) => {}
        Ok(reaped) => tracing::debug!(reaped, "reaped durable rows of finished moves"),
        Err(error) => {
            tracing::warn!("could not reap the durable rows of finished moves: {error:#}")
        }
    }
}
