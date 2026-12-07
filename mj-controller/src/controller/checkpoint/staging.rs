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
