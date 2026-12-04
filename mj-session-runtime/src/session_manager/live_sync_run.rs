use super::*;
use crate::live_sync::{self, PrepareSyncAnswer, SyncByteSource};
use mj_checkpoint::mirror::{Manifest, known_files};
use mj_core::relay::{RelayRequest, RelayResponsePayload};
use tokio_util::sync::CancellationToken;

#[cfg(test)]
pub(crate) static PUBLISH_HOOK: std::sync::Mutex<
    Option<(std::sync::mpsc::Sender<()>, std::sync::mpsc::Receiver<()>)>,
> = std::sync::Mutex::new(None);

struct RelaySource<'a> {
    client: &'a mut RelayClient,
    prepare_id: String,
    cancel: CancellationToken,
    #[cfg(test)]
    payload_bytes: u64,
    #[cfg(test)]
    base64_bytes: u64,
    #[cfg(test)]
    transfer_time: std::time::Duration,
}

impl SyncByteSource for RelaySource<'_> {
    fn read<'a>(
        &'a mut self,
        file: &'a str,
        offset: u64,
        len: u64,
    ) -> std::pin::Pin<Box<dyn std::future::Future<Output = Result<Vec<u8>>> + Send + 'a>> {
        Box::pin(async move {
            #[cfg(test)]
            let started = std::time::Instant::now();
            let response = tokio::select! {
                () = self.cancel.cancelled() => bail!("live sync cancelled"),
                response = self.client.call(RelayRequest::ReadSyncRange {
                    prepare_id: self.prepare_id.clone(), file: file.to_owned(), offset, len,
                }) => response?,
            };
            let RelayResponsePayload::SyncRange { data } = response else {
                bail!("unexpected live sync range response");
            };
            use base64::Engine as _;
            let bytes = base64::engine::general_purpose::STANDARD.decode(data)?;
            ensure!(bytes.len() as u64 == len, "live sync range length mismatch");
            #[cfg(test)]
            {
                self.payload_bytes += bytes.len() as u64;
                self.base64_bytes += (bytes.len() as u64).div_ceil(3) * 4;
                self.transfer_time += started.elapsed();
            }
            Ok(bytes)
        })
    }
}

#[cfg(test)]
#[derive(Debug, Default, Clone)]
pub(crate) struct LiveSyncMeasurement {
    pub prepare: std::time::Duration,
    pub transfer: std::time::Duration,
    pub materialize: std::time::Duration,
    pub publish: std::time::Duration,
    pub payload_bytes: u64,
    pub base64_bytes: u64,
    pub worker_read_bytes: u64,
    pub materializer_written_by_type: std::collections::BTreeMap<String, u64>,
}

#[cfg(test)]
fn process_read_bytes() -> u64 {
    std::fs::read_to_string("/proc/self/io")
        .ok()
        .and_then(|io| {
            io.lines().find_map(|line| {
                line.strip_prefix("rchar:")
                    .and_then(|v| v.trim().parse().ok())
            })
        })
        .unwrap_or(0)
}

/// Run a sync while the caller owns the session's sync exclusion.
pub async fn run_live_sync(
    target: &RelaySessionTarget,
    _guard: &mj_core::recovery_gate::ProjectMemorySyncGuard,
    trigger: String,
    cancel: CancellationToken,
    repositories: Vec<mj_core::relay::SyncRepository>,
) -> Result<()> {
    run_live_sync_inner(target, _guard, trigger, cancel, repositories, None).await
}

#[cfg(test)]
pub(crate) async fn run_live_sync_measured(
    target: &RelaySessionTarget,
    guard: &mj_core::recovery_gate::ProjectMemorySyncGuard,
    trigger: String,
    cancel: CancellationToken,
) -> Result<LiveSyncMeasurement> {
    let mut measurement = LiveSyncMeasurement::default();
    live_sync::MATERIALIZER_BYTES
        .scope(
            std::cell::RefCell::new(std::collections::HashMap::new()),
            async {
                run_live_sync_inner(
                    target,
                    guard,
                    trigger,
                    cancel,
                    Vec::new(),
                    Some(&mut measurement),
                )
                .await?;
                let counts = live_sync::MATERIALIZER_BYTES.with(|counts| counts.borrow().clone());
                measurement.materializer_written_by_type = counts
                    .into_iter()
                    .map(|(kind, bytes)| (kind.to_owned(), bytes))
                    .collect();
                Ok::<_, anyhow::Error>(())
            },
        )
        .await?;
    Ok(measurement)
}

async fn run_live_sync_inner(
    target: &RelaySessionTarget,
    _guard: &mj_core::recovery_gate::ProjectMemorySyncGuard,
    trigger: String,
    cancel: CancellationToken,
    repositories: Vec<mj_core::relay::SyncRepository>,
    #[cfg(test)] mut measurement: Option<&mut LiveSyncMeasurement>,
    #[cfg(not(test))] _measurement: Option<&mut ()>,
) -> Result<()> {
    let session_id = target.session_id.clone();
    let record = mj_core::runtime::spawn_blocking({
        let session_id = session_id.clone();
        move || crate::database::load_published_generation(&session_id)
    })
    .await??;
    let published: Option<Manifest> = record
        .as_ref()
        .map(|r| serde_json::from_str(&r.manifest_json))
        .transpose()?;
    let generation = match record.as_ref() {
        Some(record) => record
            .generation
            .checked_add(1)
            .context("mirror generation overflow")?,
        None => 1,
    };
    let bulk_spec = target
        .spec
        .ssh_bulk_variant()
        .unwrap_or_else(|| target.spec.clone());
    #[cfg(test)]
    let prepare_started = std::time::Instant::now();
    #[cfg(test)]
    let worker_read_before = process_read_bytes();
    let mut client = tokio::select! {
        () = cancel.cancelled() => bail!("live sync cancelled"),
        result = RelayClient::connect(&bulk_spec, &session_id) => result?,
    };
    ensure!(
        client.protocol_version() >= mj_core::relay::RELAY_LIVE_SYNC_PROTOCOL,
        "worker does not support live sync"
    );
    let bulk = &mut client;
    let expected_ids: Vec<String> = if repositories.is_empty() {
        vec![String::new()]
    } else {
        repositories
            .iter()
            .map(|repository| repository.id.clone())
            .collect()
    };
    let unresolved = repositories.is_empty();
    let mut primary_id = repositories
        .iter()
        .find(|repo| repo.primary)
        .map(|repo| repo.id.clone())
        .unwrap_or_default();
    let capture_time = chrono::Utc::now();
    let response = tokio::select! {
        () = cancel.cancelled() => bail!("live sync cancelled"),
        result = bulk.call(RelayRequest::PrepareSync { known: known_files(published.as_ref()), repositories }) => result?,
    };
    let RelayResponsePayload::SyncPrepared {
        prepare_id,
        mut files,
        worker_fields_ordinal,
        mut git,
    } = response
    else {
        bail!("unexpected live sync preparation response");
    };
    ensure!(
        git.iter()
            .map(|capture| &capture.id)
            .eq(expected_ids.iter()),
        "worker returned an unexpected repository capture list"
    );
    if unresolved
        && let Some(old) = published.as_ref()
        && let Some(primary) = old.primary_repository.as_ref()
    {
        primary_id = primary.clone();
        files.retain(|file| !file.path.starts_with("git/"));
        git = if matches!(old.git, mj_core::relay::GitCapture::Borrowed) {
            vec![mj_core::relay::RepositoryGitCapture {
                id: primary.clone(),
                capture: mj_core::relay::GitCapture::Borrowed,
            }]
        } else {
            old.repositories_covered
                .iter()
                .map(|id| mj_core::relay::RepositoryGitCapture {
                    id: id.clone(),
                    capture: mj_core::relay::GitCapture::Failed {
                        error: "repository layout unavailable".into(),
                    },
                })
                .collect()
        };
    }
    let checkpoint_time = mj_core::runtime::spawn_blocking({
        let session_id = session_id.clone();
        move || crate::database::load_session_checkpoint(&session_id)
    })
    .await??
    .map(|checkpoint| chrono::DateTime::parse_from_rfc3339(&checkpoint.created_at))
    .transpose()
    .context("invalid checkpoint creation time")?;
    let answer = PrepareSyncAnswer {
        capture_time,
        checkpoint_time,
        files,
        worker_fields_ordinal,
        git,
        primary_id,
    };
    #[cfg(test)]
    if let Some(metrics) = measurement.as_deref_mut() {
        metrics.prepare = prepare_started.elapsed();
        metrics.worker_read_bytes = process_read_bytes().saturating_sub(worker_read_before);
    }
    let layout = mj_core::config::DataLayout::current();
    let dir = layout.session_mirror_build_dir(&session_id, "");
    let mut source = RelaySource {
        client: bulk,
        prepare_id: prepare_id.clone(),
        cancel: cancel.clone(),
        #[cfg(test)]
        payload_bytes: 0,
        #[cfg(test)]
        base64_bytes: 0,
        #[cfg(test)]
        #[cfg(test)]
        transfer_time: std::time::Duration::ZERO,
    };
    let result = async {
        #[cfg(test)]
        let materialize_started = std::time::Instant::now();
        let built = live_sync::materialize_generation(
            &dir,
            published.as_ref(),
            &answer,
            trigger,
            &mut source,
            &cancel,
        )
        .await?;
        #[cfg(test)]
        if let Some(metrics) = measurement.as_deref_mut() {
            metrics.transfer = source.transfer_time;
            metrics.payload_bytes = source.payload_bytes;
            metrics.base64_bytes = source.base64_bytes;
            metrics.materialize = materialize_started
                .elapsed()
                .saturating_sub(source.transfer_time);
        }
        if cancel.is_cancelled() {
            bail!("live sync cancelled");
        }
        let build_name = built
            .build_dir
            .path()
            .file_name()
            .context("missing mirror build name")?
            .to_str()
            .context("non-UTF8 mirror build name")?
            .to_owned();
        let manifest_json = serde_json::to_string(&built.manifest)?;
        {
            use tokio::io::AsyncWriteExt;
            let mut file = tokio::fs::OpenOptions::new()
                .write(true)
                .truncate(true)
                .open(built.build_dir.path().join("manifest.json"))
                .await?;
            file.write_all(manifest_json.as_bytes()).await?;
            file.sync_all().await?;
        }
        let ordinal = i64::try_from(worker_fields_ordinal)?;
        #[cfg(test)]
        let publish_started = std::time::Instant::now();
        let outcome = mj_core::runtime::spawn_blocking({
            let session_id = session_id.clone();
            let build_name = build_name.clone();
            let build_dir = built.build_dir;
            move || {
                #[cfg(test)]
                if let Some((started, release)) = PUBLISH_HOOK.lock().unwrap().take() {
                    started.send(()).unwrap();
                    release.recv().unwrap();
                }
                let outcome = crate::database::publish_generation(
                    &session_id,
                    generation,
                    ordinal,
                    &build_name,
                    &manifest_json,
                )?;
                if matches!(outcome, crate::database::PublishOutcome::Published { .. }) {
                    let _ = build_dir.keep();
                }
                Ok::<_, anyhow::Error>(outcome)
            }
        })
        .await??;
        #[cfg(test)]
        if let Some(metrics) = measurement.as_deref_mut() {
            metrics.publish = publish_started.elapsed();
        }
        match outcome {
            crate::database::PublishOutcome::Published { replaced_build_dir } => {
                if let Some(old) = replaced_build_dir {
                    tokio::fs::remove_dir_all(layout.session_mirror_build_dir(&session_id, &old))
                        .await?;
                }
                for path in built.unreferenced {
                    match tokio::fs::remove_file(path).await {
                        Ok(()) => {}
                        Err(e) if e.kind() == std::io::ErrorKind::NotFound => {}
                        Err(e) => return Err(e.into()),
                    }
                }
            }
            crate::database::PublishOutcome::Stale => {}
        }
        Ok(())
    }
    .await;
    if !cancel.is_cancelled() {
        let release = tokio::select! {
            () = cancel.cancelled() => return result,
            release = source.client.call(RelayRequest::ReleaseSync { prepare_id }) => release,
        };
        let release = match release {
            Ok(RelayResponsePayload::SyncReleased) => Ok(()),
            Ok(_) => Err(anyhow::anyhow!("unexpected live sync release response")),
            Err(error) => Err(error.context("release live sync staging")),
        };
        return match (result, release) {
            (Ok(()), release) => release,
            (Err(error), Ok(())) => Err(error),
            (Err(error), Err(release)) => {
                Err(error.context(format!("also failed to release staging: {release:#}")))
            }
        };
    }
    result
}
