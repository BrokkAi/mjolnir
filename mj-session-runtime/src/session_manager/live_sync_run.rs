use super::*;
use crate::live_sync::{self, PrepareSyncAnswer, SyncByteSource};
use mj_checkpoint::mirror::{Manifest, known_files};
use mj_core::relay::{RelayRequest, RelayResponsePayload};
use tokio_util::sync::CancellationToken;

struct RelaySource<'a> {
    client: &'a mut RelayClient,
    prepare_id: String,
    cancel: CancellationToken,
}

impl SyncByteSource for RelaySource<'_> {
    fn read<'a>(
        &'a mut self,
        file: &'a str,
        offset: u64,
        len: u64,
    ) -> std::pin::Pin<Box<dyn std::future::Future<Output = Result<Vec<u8>>> + Send + 'a>> {
        Box::pin(async move {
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
            Ok(bytes)
        })
    }
}

/// Run a sync while the caller owns the session's sync exclusion.
pub async fn run_live_sync(
    target: &RelaySessionTarget,
    _guard: &mj_core::recovery_gate::ProjectMemorySyncGuard,
    trigger: String,
    cancel: CancellationToken,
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
    let mut client = tokio::select! {
        () = cancel.cancelled() => bail!("live sync cancelled"),
        result = RelayClient::connect(&bulk_spec, &session_id) => result?,
    };
    ensure!(
        client.protocol_version() >= mj_core::relay::RELAY_LIVE_SYNC_PROTOCOL,
        "worker does not support live sync"
    );
    let bulk = &mut client;
    let response = tokio::select! {
        () = cancel.cancelled() => bail!("live sync cancelled"),
        result = bulk.call(RelayRequest::PrepareSync { known: known_files(published.as_ref()) }) => result?,
    };
    let RelayResponsePayload::SyncPrepared {
        prepare_id,
        files,
        worker_fields_ordinal,
        git,
    } = response
    else {
        bail!("unexpected live sync preparation response");
    };
    let answer = PrepareSyncAnswer {
        files,
        worker_fields_ordinal,
        git,
    };
    let layout = mj_core::config::DataLayout::current();
    let dir = layout.session_mirror_build_dir(&session_id, "");
    let mut source = RelaySource {
        client: bulk,
        prepare_id: prepare_id.clone(),
        cancel: cancel.clone(),
    };
    let result = async {
        let built = live_sync::materialize_generation(
            &dir,
            published.as_ref(),
            &answer,
            trigger,
            &mut source,
            &cancel,
        )
        .await?;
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
        let ordinal = i64::try_from(worker_fields_ordinal)?;
        let outcome = mj_core::runtime::spawn_blocking({
            let session_id = session_id.clone();
            let build_name = build_name.clone();
            let build_dir = built.build_dir;
            move || {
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
