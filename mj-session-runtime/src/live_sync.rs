//! Materialization of an unpublished mirror generation.

use anyhow::{Context, Result, ensure};
#[cfg(test)]
use mj_core::relay::protocol::KnownFileState;
use mj_core::relay::protocol::{
    GitCapture, RepositoryGitCapture, SyncFile, SyncFileDelta, SyncType,
};
use sha2::{Digest, Sha256};
use std::{
    collections::{HashMap, HashSet},
    future::Future,
    path::{Path, PathBuf},
    pin::Pin,
};

/// The sync stopped because its cancellation token fired: a preemption by a
/// checkpoint or a lifecycle operation, not a failure to report.
#[derive(Debug)]
pub(crate) struct SyncCancelled;

impl std::fmt::Display for SyncCancelled {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("live sync cancelled")
    }
}

impl std::error::Error for SyncCancelled {}

#[cfg(test)]
tokio::task_local! {
    pub(crate) static MATERIALIZER_BYTES: std::cell::RefCell<HashMap<&'static str, u64>>;
}

#[cfg(test)]
fn record_materializer_write(kind: SyncType, bytes: usize) {
    let name = match kind {
        SyncType::AppendLog => "append_log",
        SyncType::CompressedAppendLog => "compressed_append_log",
        SyncType::WholeFile => "whole_file",
        SyncType::SqlitePages => "sqlite_pages",
    };
    let _ = MATERIALIZER_BYTES.try_with(|counts| {
        *counts.borrow_mut().entry(name).or_default() += bytes as u64;
    });
}
use tokio::io::{AsyncReadExt, AsyncSeekExt, AsyncWriteExt};
use tokio_util::sync::CancellationToken;

pub(crate) trait SyncByteSource: Send {
    fn read<'a>(
        &'a mut self,
        file: &'a str,
        offset: u64,
        len: u64,
    ) -> Pin<Box<dyn Future<Output = Result<Vec<u8>>> + Send + 'a>>;
}

pub(crate) struct PrepareSyncAnswer {
    pub files: Vec<SyncFile>,
    pub worker_fields_ordinal: u64,
    pub git: Vec<RepositoryGitCapture>,
    pub primary_id: String,
    pub capture_time: chrono::DateTime<chrono::Utc>,
    pub checkpoint_time: Option<chrono::DateTime<chrono::FixedOffset>>,
}

#[cfg(test)]
use mj_checkpoint::mirror::known_files;
use mj_checkpoint::mirror::{Manifest, ManifestFile, SqlitePatch};

pub(crate) struct BuiltGeneration {
    pub build_dir: tempfile::TempDir,
    pub manifest: Manifest,
    pub unreferenced: Vec<PathBuf>,
}

async fn open_published_file(
    session_dir: &Path,
    file: &ManifestFile,
) -> Result<Box<dyn tokio::io::AsyncRead + Send + Unpin>> {
    let directory = session_dir.to_owned();
    let file = file.clone();
    let reader = mj_core::runtime::spawn_blocking(move || {
        mj_checkpoint::mirror::open_published_file(&directory, &file)
    })
    .await??;
    let stream = futures::stream::try_unfold(reader, |mut reader| async move {
        mj_core::runtime::spawn_blocking(move || -> std::io::Result<_> {
            use std::io::Read as _;
            let mut bytes = vec![0; 1024 * 1024];
            let len = reader.read(&mut bytes)?;
            if len == 0 {
                return Ok(None);
            }
            bytes.truncate(len);
            Ok(Some((axum::body::Bytes::from(bytes), reader)))
        })
        .await
        .map_err(std::io::Error::other)?
    });
    Ok(Box::new(tokio_util::io::StreamReader::new(Box::pin(
        stream,
    ))))
}

const CHUNK: u64 = 1024 * 1024;
async fn transfer(
    source: &mut dyn SyncByteSource,
    path: &str,
    sync_type: SyncType,
    start: u64,
    len: u64,
    output: &mut tokio::fs::File,
    cancel: &CancellationToken,
) -> Result<String> {
    #[cfg(not(test))]
    let _ = sync_type;
    let mut hash = Sha256::new();
    let mut done = 0;
    while done < len {
        ensure!(!cancel.is_cancelled(), SyncCancelled);
        let n = (len - done).min(CHUNK);
        let data = tokio::select! {
            result = source.read(path, start + done, n) => result?,
            () = cancel.cancelled() => anyhow::bail!(SyncCancelled),
        };
        ensure!(data.len() as u64 == n, "short sync read for {path}");
        hash.update(&data);
        output.write_all(&data).await?;
        #[cfg(test)]
        record_materializer_write(sync_type, data.len());
        done += n;
    }
    Ok(mj_core::hex::lower_hex(hash.finalize()))
}
// Only the final partial chunk can change when a published log grows.
#[cfg(test)]
tokio::task_local! { static LOG_HASH_READ_BYTES: std::cell::Cell<u64>; }

async fn log_integrity(
    path: &Path,
    len: u64,
    previous_len: u64,
    old_hashes: &[String],
    cancel: &CancellationToken,
) -> Result<(Vec<String>, String)> {
    let full_chunks = (previous_len / CHUNK) as usize;
    ensure!(
        old_hashes.len() == previous_len.div_ceil(CHUNK) as usize,
        "invalid published chunk hashes"
    );
    let mut hashes = old_hashes[..full_chunks].to_vec();
    let mut file = tokio::fs::File::open(path).await?;
    file.seek(std::io::SeekFrom::Start(full_chunks as u64 * CHUNK))
        .await?;
    let mut remaining = len - full_chunks as u64 * CHUNK;
    let mut buf = vec![0; CHUNK as usize];
    while remaining > 0 {
        ensure!(!cancel.is_cancelled(), SyncCancelled);
        let n = remaining.min(CHUNK) as usize;
        file.read_exact(&mut buf[..n]).await?;
        #[cfg(test)]
        let _ = LOG_HASH_READ_BYTES.try_with(|v| v.set(v.get() + n as u64));
        hashes.push(mj_core::hex::lower_hex(Sha256::digest(&buf[..n])));
        remaining -= n as u64;
    }
    let tail_len = len.min(64 * 1024) as usize;
    file.seek(std::io::SeekFrom::Start(len - tail_len as u64))
        .await?;
    file.read_exact(&mut buf[..tail_len]).await?;
    #[cfg(test)]
    let _ = LOG_HASH_READ_BYTES.try_with(|v| v.set(v.get() + tail_len as u64));
    Ok((
        hashes,
        mj_core::hex::lower_hex(Sha256::digest(&buf[..tail_len])),
    ))
}
async fn copy_chunks(
    input: &mut (impl tokio::io::AsyncRead + Unpin + ?Sized),
    output: &mut tokio::fs::File,
    sync_type: SyncType,
    cancel: &CancellationToken,
) -> Result<()> {
    #[cfg(not(test))]
    let _ = sync_type;
    let mut buffer = vec![0; CHUNK as usize];
    loop {
        ensure!(!cancel.is_cancelled(), SyncCancelled);
        let len = input.read(&mut buffer).await?;
        if len == 0 {
            break;
        }
        output.write_all(&buffer[..len]).await?;
        #[cfg(test)]
        record_materializer_write(sync_type, len);
    }
    Ok(())
}
async fn retain_sqlite_files(
    session_dir: &Path,
    build_name: &std::ffi::OsStr,
    index: usize,
    old: &ManifestFile,
) -> Result<(PathBuf, Vec<SqlitePatch>)> {
    let base = PathBuf::from(build_name).join(format!("db-{index}-base"));
    tokio::fs::hard_link(session_dir.join(&old.storage), session_dir.join(&base)).await?;
    let mut patches = Vec::new();
    for (number, patch) in old.patches.iter().enumerate() {
        let storage = PathBuf::from(build_name).join(format!("db-{index}-patch-{number}"));
        tokio::fs::hard_link(session_dir.join(&patch.storage), session_dir.join(&storage)).await?;
        patches.push(SqlitePatch {
            storage,
            pages: patch.pages.clone(),
            page_count: patch.page_count,
            data_offset: patch.data_offset,
        });
    }
    Ok((base, patches))
}
#[cfg(test)]
tokio::task_local! {
    static SYNCED_DIRS: std::cell::RefCell<Vec<PathBuf>>;
}

async fn sync_dir(path: PathBuf) -> Result<()> {
    #[cfg(test)]
    let _ = SYNCED_DIRS.try_with(|dirs| dirs.borrow_mut().push(path.clone()));
    mj_core::runtime::spawn_blocking(move || mj_core::config::sync_directory(&path)).await??;
    Ok(())
}

async fn create_private_dir(path: PathBuf) -> Result<()> {
    mj_core::runtime::spawn_blocking(move || {
        mj_core::config::create_owner_only_directory(&path)?;
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt as _;
            let metadata = std::fs::symlink_metadata(&path)?;
            ensure!(
                metadata.file_type().is_dir(),
                "mirror path is not a directory"
            );
            std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o700))?;
        }
        Ok::<_, anyhow::Error>(())
    })
    .await??;
    Ok(())
}

async fn create_private_file(path: impl AsRef<Path>) -> Result<tokio::fs::File> {
    let mut options = tokio::fs::OpenOptions::new();
    options.write(true).create_new(true);
    #[cfg(unix)]
    options.mode(0o600);
    Ok(options.open(path).await?)
}

#[cfg(test)]
pub(crate) async fn materialize_generation(
    session_dir: &Path,
    published: Option<&Manifest>,
    answer: &PrepareSyncAnswer,
    trigger: String,
    source: &mut dyn SyncByteSource,
    cancel: &CancellationToken,
) -> Result<BuiltGeneration> {
    materialize_generation_with_intent(
        session_dir,
        published,
        answer,
        trigger,
        source,
        cancel,
        false,
    )
    .await
}

pub(crate) async fn materialize_generation_with_intent(
    session_dir: &Path,
    published: Option<&Manifest>,
    answer: &PrepareSyncAnswer,
    trigger: String,
    source: &mut dyn SyncByteSource,
    cancel: &CancellationToken,
    history_only: bool,
) -> Result<BuiltGeneration> {
    ensure!(
        !history_only
            || (answer.git.is_empty() && answer.files.iter().all(|f| !f.path.starts_with("git/"))),
        "history-only sync supplied Git parts"
    );
    let mirror_root = session_dir
        .parent()
        .context("mirror session has no parent")?;
    create_private_dir(mirror_root.to_owned()).await?;
    create_private_dir(session_dir.to_owned()).await?;
    let build = tempfile::Builder::new()
        .prefix("build-")
        .tempdir_in(session_dir)?;
    let build_name = build
        .path()
        .file_name()
        .context("build directory name")?
        .to_owned();
    let live = session_dir.join(mj_core::config::SESSION_MIRROR_LIVE_DIR);
    create_private_dir(live.clone()).await?;
    // A prior failed writer may have left an unpublished tail. The actor owns
    // the exclusive sync slot, and readers are limited to the published prefix.
    for old in published.into_iter().flat_map(|m| &m.files) {
        ensure!(!cancel.is_cancelled(), SyncCancelled);
        if matches!(
            old.sync_type,
            SyncType::AppendLog | SyncType::CompressedAppendLog
        ) {
            let file = tokio::fs::OpenOptions::new()
                .write(true)
                .open(session_dir.join(&old.storage))
                .await?;
            let len = file.metadata().await?.len();
            ensure!(len >= old.len, "published live log is truncated");
            if len > old.len {
                file.set_len(old.len).await?;
                file.sync_all().await?;
            }
        }
    }
    let mut previous: HashMap<_, _> = published
        .into_iter()
        .flat_map(|m| &m.files)
        .map(|f| (f.path.clone(), f))
        .collect();
    let mut seen = HashSet::new();
    let mut files = Vec::new();
    let mut items = answer.files.clone();
    let mut git_ordinals = std::collections::BTreeMap::new();
    let mut retained_checkouts = std::collections::BTreeMap::new();
    let mut git_capture_times = std::collections::BTreeMap::new();
    let mut repositories_covered = Vec::new();
    let mut primary_capture = GitCapture::Captured;
    ensure!(
        answer.git.is_empty()
            || answer
                .git
                .iter()
                .filter(|result| result.id == answer.primary_id)
                .count()
                == 1,
        "Git capture must report the primary exactly once"
    );
    let mut git_ids = HashSet::new();
    for result in &answer.git {
        ensure!(
            git_ids.insert(&result.id),
            "duplicate Git capture for {}",
            result.id
        );
        let id = &result.id;
        let primary = id == &answer.primary_id;
        if primary {
            primary_capture = result.capture.clone();
        }
        let prefix = if id.is_empty() {
            "git/".to_owned()
        } else {
            format!("git/{id}/")
        };
        match &result.capture {
            GitCapture::Borrowed => {}
            GitCapture::Retained { checkout } => {
                ensure!(
                    checkout.is_absolute(),
                    "retained checkout path is not absolute"
                );
                ensure!(
                    !items.iter().any(|f| f.path.starts_with(&prefix)),
                    "retained checkout supplied Git files for {id}"
                );
                retained_checkouts.insert(id.clone(), checkout.clone());
            }
            GitCapture::Captured => {
                ensure!(
                    items
                        .iter()
                        .any(|f| mj_checkpoint::mirror::git_part(&f.path, "")
                            == Some((id.as_str(), "metadata.json"))),
                    "Git capture missing metadata for {id}"
                );
                ensure!(
                    items
                        .iter()
                        .any(|f| mj_checkpoint::mirror::git_part(&f.path, "")
                            == Some((id.as_str(), "checkout.json"))),
                    "Git capture missing checkout metadata for {id}"
                );
                git_ordinals.insert(id.clone(), answer.worker_fields_ordinal);
                git_capture_times.insert(id.clone(), answer.capture_time.to_rfc3339());
                if !id.is_empty() {
                    repositories_covered.push(id.clone());
                }
            }
            GitCapture::Failed { .. } => {
                ensure!(
                    !items.iter().any(|f| f.path.starts_with(&prefix)),
                    "failed capture supplied Git files for {id}"
                );
                if let Some(old) = published {
                    let ordinal = old
                        .git_ordinals
                        .get(id)
                        .copied()
                        .or_else(|| primary.then_some(old.git_ordinal).flatten());
                    let captured = old
                        .git_capture_times
                        .as_ref()
                        .and_then(|times| times.get(id));
                    let eligible = match (answer.checkpoint_time, captured) {
                        (Some(checkpoint), Some(time)) => {
                            chrono::DateTime::parse_from_rfc3339(time)
                                .context("invalid Git capture time")?
                                >= checkpoint
                        }
                        (Some(_), None) => false,
                        (None, _) => true,
                    };
                    if let Some(ordinal) = ordinal.filter(|_| eligible) {
                        let legacy =
                            primary && !old.files.iter().any(|f| f.path.starts_with(&prefix));
                        let old_prefix = if legacy { "git/" } else { &prefix };
                        for file in old.files.iter().filter(|f| {
                            if legacy {
                                mj_checkpoint::mirror::git_part(&f.path, "")
                                    .is_some_and(|(id, _)| id.is_empty())
                            } else {
                                f.path.starts_with(old_prefix)
                            }
                        }) {
                            let path = if legacy {
                                format!("{prefix}{}", &file.path[old_prefix.len()..])
                            } else {
                                file.path.clone()
                            };
                            previous.insert(path.clone(), file);
                            items.push(SyncFile {
                                path,
                                sync_type: file.sync_type,
                                inode: file.inode.clone(),
                                delta: SyncFileDelta::Unchanged,
                            });
                        }
                        ensure!(
                            items
                                .iter()
                                .any(|item| mj_checkpoint::mirror::git_part(&item.path, "")
                                    == Some((id.as_str(), "metadata.json")))
                                && items.iter().any(|item| mj_checkpoint::mirror::git_part(
                                    &item.path, ""
                                ) == Some((
                                    id.as_str(),
                                    "checkout.json"
                                ))),
                            "previous Git capture is incomplete for {id}"
                        );
                        git_ordinals.insert(id.clone(), ordinal);
                        if let Some(time) = captured {
                            git_capture_times.insert(id.clone(), time.clone());
                        }
                        if !id.is_empty() {
                            repositories_covered.push(id.clone());
                        }
                    }
                }
                ensure!(
                    !primary || git_ordinals.contains_key(id) || answer.checkpoint_time.is_some(),
                    "primary Git capture failed without a previous Git capture"
                );
            }
        }
    }
    let git_ordinal = git_ordinals.get(&answer.primary_id).copied();
    for (index, item) in items.iter().enumerate() {
        ensure!(!cancel.is_cancelled(), SyncCancelled);
        ensure!(
            !item.path.is_empty()
                && Path::new(&item.path)
                    .components()
                    .all(|c| matches!(c, std::path::Component::Normal(_))),
            "invalid sync path"
        );
        ensure!(seen.insert(&item.path), "duplicate sync path {}", item.path);
        let old = previous.get(item.path.as_str()).copied();
        let mut f = ManifestFile {
            path: item.path.clone(),
            sync_type: item.sync_type,
            inode: item.inode.clone(),
            storage: PathBuf::new(),
            len: 0,
            sha256: None,
            chunk_hashes: Vec::new(),
            tail_sha256: None,
            page_size: None,
            page_hashes: Vec::new(),
            patches: Vec::new(),
        };
        match &item.delta {
            SyncFileDelta::Unchanged => {
                let old = old.context("unchanged file has no published version")?;
                ensure!(
                    old.sync_type == item.sync_type,
                    "sync type changed for unchanged file"
                );
                f = old.clone();
                f.inode = item.inode.clone();
                if item.sync_type == SyncType::SqlitePages {
                    (f.storage, f.patches) =
                        retain_sqlite_files(session_dir, &build_name, index, old).await?;
                } else if !matches!(
                    item.sync_type,
                    SyncType::AppendLog | SyncType::CompressedAppendLog
                ) {
                    let relative = PathBuf::from(&build_name).join(format!("retained-{index}"));
                    let destination = session_dir.join(&relative);
                    if tokio::fs::hard_link(session_dir.join(&old.storage), &destination)
                        .await
                        .is_err()
                    {
                        let mut input =
                            tokio::fs::File::open(session_dir.join(&old.storage)).await?;
                        let mut output = create_private_file(&destination).await?;
                        copy_chunks(&mut input, &mut output, old.sync_type, cancel).await?;
                        output.sync_all().await?;
                    }
                    // A hard link refers to the already-synced published file.
                    f.storage = relative;
                }
            }
            SyncFileDelta::Whole { len, sha256 } => {
                ensure!(
                    item.sync_type != SyncType::SqlitePages,
                    "whole SQLite file is not a page delta"
                );
                let relative = if matches!(
                    item.sync_type,
                    SyncType::AppendLog | SyncType::CompressedAppendLog
                ) {
                    PathBuf::from(mj_core::config::SESSION_MIRROR_LIVE_DIR)
                        .join(format!("{}-{index}", build_name.to_string_lossy()))
                } else {
                    PathBuf::from(&build_name).join(format!("file-{index}-{sha256}"))
                };
                ensure!(
                    sha256.len() == 64 && sha256.bytes().all(|c| c.is_ascii_hexdigit()),
                    "invalid hash"
                );
                let path = session_dir.join(&relative);
                let mut output = create_private_file(&path).await?;
                ensure!(
                    transfer(
                        source,
                        &item.path,
                        item.sync_type,
                        0,
                        *len,
                        &mut output,
                        cancel
                    )
                    .await?
                        == *sha256,
                    "hash mismatch for {}",
                    item.path
                );
                output.sync_all().await?;
                f.storage = relative;
                f.len = *len;
                if matches!(
                    item.sync_type,
                    SyncType::AppendLog | SyncType::CompressedAppendLog
                ) {
                    let (hashes, tail) = log_integrity(&path, *len, 0, &[], cancel).await?;
                    f.chunk_hashes = hashes;
                    f.tail_sha256 = Some(tail);
                } else {
                    f.sha256 = Some(sha256.clone());
                }
            }
            SyncFileDelta::Append {
                from,
                to,
                range_sha256,
            } => {
                ensure!(
                    matches!(
                        item.sync_type,
                        SyncType::AppendLog | SyncType::CompressedAppendLog
                    ),
                    "append on non-log"
                );
                let old = old.context("append has no published version")?;
                ensure!(
                    old.sync_type == item.sync_type && old.len == *from && to >= from,
                    "invalid append bounds"
                );
                let path = session_dir.join(&old.storage);
                ensure!(
                    tokio::fs::metadata(&path).await?.len() == *from,
                    "live log length differs from published length"
                );
                let staging = build.path().join(format!("append-{index}"));
                let mut tmp = create_private_file(&staging).await?;
                ensure!(
                    transfer(
                        source,
                        &item.path,
                        item.sync_type,
                        *from,
                        to - from,
                        &mut tmp,
                        cancel
                    )
                    .await?
                        == *range_sha256,
                    "hash mismatch for {}",
                    item.path
                );
                tmp.flush().await?;
                drop(tmp);
                let mut input = tokio::fs::File::open(&staging).await?;
                let mut output = tokio::fs::OpenOptions::new()
                    .append(true)
                    .open(&path)
                    .await?;
                copy_chunks(&mut input, &mut output, item.sync_type, cancel).await?;
                output.sync_all().await?;
                tokio::fs::remove_file(staging).await?;
                f.storage = old.storage.clone();
                f.len = *to;
                let (hashes, tail) =
                    log_integrity(&path, *to, *from, &old.chunk_hashes, cancel).await?;
                f.chunk_hashes = hashes;
                f.tail_sha256 = Some(tail);
            }
            SyncFileDelta::Pages {
                page_size,
                page_count,
                changed,
            } => {
                ensure!(
                    item.sync_type == SyncType::SqlitePages
                        && *page_size >= 512
                        && page_size.is_power_of_two()
                        && *page_size <= 65536,
                    "invalid SQLite page size"
                );
                let reset = old.is_some_and(|old| old.page_size != Some(*page_size));
                if reset {
                    let pages: HashSet<_> = changed.iter().copied().collect();
                    ensure!(
                        pages.len() == *page_count as usize
                            && changed.len() == pages.len()
                            && pages.iter().all(|page| *page < *page_count),
                        "SQLite page size changed without all pages"
                    );
                }
                if let Some(old) = old {
                    ensure!(
                        old.sync_type == SyncType::SqlitePages,
                        "SQLite sync type changed"
                    );
                }
                if reset {
                    let base = PathBuf::from(&build_name).join(format!("db-{index}-base"));
                    let mut out = create_private_file(session_dir.join(&base)).await?;
                    let mut hashes = vec![String::new(); *page_count as usize];
                    for page in changed {
                        let offset = u64::from(*page) * u64::from(*page_size);
                        out.seek(std::io::SeekFrom::Start(offset)).await?;
                        hashes[*page as usize] = transfer(
                            source,
                            &item.path,
                            item.sync_type,
                            offset,
                            u64::from(*page_size),
                            &mut out,
                            cancel,
                        )
                        .await?;
                    }
                    out.sync_all().await?;
                    f.storage = base;
                    f.len = u64::from(*page_size) * u64::from(*page_count);
                    f.page_size = Some(*page_size);
                    f.page_hashes = hashes;
                    files.push(f);
                    continue;
                }
                let (base, mut patches) = if let Some(old) = old {
                    retain_sqlite_files(session_dir, &build_name, index, old).await?
                } else {
                    let base = PathBuf::from(&build_name).join(format!("db-{index}-base"));
                    create_private_file(session_dir.join(&base))
                        .await?
                        .sync_all()
                        .await?;
                    (base, Vec::new())
                };
                let mut hashes = old.map_or_else(Vec::new, |old| old.page_hashes.clone());
                hashes.resize(*page_count as usize, String::new());
                let storage =
                    PathBuf::from(&build_name).join(format!("db-{index}-patch-{}", patches.len()));
                let mut out = create_private_file(session_dir.join(&storage)).await?;
                let mut header = serde_json::to_vec(
                    &serde_json::json!({ "page_count": page_count, "pages": changed }),
                )?;
                header.push(b'\n');
                out.write_all(&header).await?;
                let mut pages = HashSet::new();
                for page in changed {
                    ensure!(
                        *page < *page_count && pages.insert(*page),
                        "invalid changed page"
                    );
                    let offset = u64::from(*page) * u64::from(*page_size);
                    hashes[*page as usize] = transfer(
                        source,
                        &item.path,
                        item.sync_type,
                        offset,
                        u64::from(*page_size),
                        &mut out,
                        cancel,
                    )
                    .await?;
                }
                ensure!(
                    hashes.iter().all(|hash| !hash.is_empty()),
                    "missing appended SQLite page"
                );
                out.sync_all().await?;
                patches.push(SqlitePatch {
                    storage,
                    pages: changed.clone(),
                    page_count: *page_count,
                    data_offset: header.len() as u64,
                });
                f.storage = base;
                f.patches = patches;
                f.len = u64::from(*page_size) * u64::from(*page_count);
                f.page_size = Some(*page_size);
                f.page_hashes = hashes;
                // Once patches exceed the base, compaction bounds storage and
                // restore-read amplification relative to the database itself.
                let base_size = tokio::fs::metadata(session_dir.join(&f.storage))
                    .await?
                    .len();
                let patch_size: u64 = f
                    .patches
                    .iter()
                    .map(|p| p.data_offset + p.pages.len() as u64 * u64::from(*page_size))
                    .sum();
                if patch_size > base_size {
                    let compact = PathBuf::from(&build_name).join(format!("db-{index}-compact"));
                    let mut input = open_published_file(session_dir, &f).await?;
                    let mut output = create_private_file(session_dir.join(&compact)).await?;
                    copy_chunks(&mut *input, &mut output, item.sync_type, cancel).await?;
                    output.sync_all().await?;
                    drop(input);
                    tokio::fs::remove_file(session_dir.join(&f.storage)).await?;
                    for patch in &f.patches {
                        tokio::fs::remove_file(session_dir.join(&patch.storage)).await?;
                    }
                    f.storage = compact;
                    f.patches.clear();
                }
            }
        }
        files.push(f);
    }
    ensure!(!cancel.is_cancelled(), SyncCancelled);
    let mut git_notices = Vec::new();
    for metadata in files
        .iter()
        .filter(|file| file.path.starts_with("git/") && file.path.ends_with("/metadata.json"))
    {
        let bytes = tokio::fs::read(session_dir.join(&metadata.storage)).await?;
        let metadata: mj_core::archive::WorkspaceSnapshotMetadata =
            serde_json::from_slice(&bytes).context("parse Git capture metadata")?;
        git_notices.extend(metadata.notices);
    }
    let manifest = Manifest {
        files,
        repositories_covered,
        primary_repository: (!answer.primary_id.is_empty()).then(|| answer.primary_id.clone()),
        worker_fields_ordinal: answer.worker_fields_ordinal,
        trigger,
        git: primary_capture,
        git_ordinal,
        git_ordinals,
        retained_checkouts,
        git_capture_times: Some(git_capture_times),
        history_only,
        git_notices,
    };
    sync_dir(live.clone()).await?;
    sync_dir(build.path().to_owned()).await?;
    sync_dir(session_dir.to_owned()).await?;
    ensure!(!cancel.is_cancelled(), SyncCancelled);
    let mut manifest_file = create_private_file(build.path().join("manifest.json")).await?;
    manifest_file
        .write_all(&serde_json::to_vec(&manifest)?)
        .await?;
    manifest_file.sync_all().await?;
    sync_dir(live.clone()).await?;
    sync_dir(build.path().to_owned()).await?;
    sync_dir(session_dir.to_owned()).await?;
    // Persist the session and mirror-root entries before publishing the row.
    sync_dir(mirror_root.to_owned()).await?;
    sync_dir(
        mirror_root
            .parent()
            .context("mirror root has no parent")?
            .to_owned(),
    )
    .await?;
    let references = |manifest: &Manifest| -> HashSet<PathBuf> {
        manifest
            .files
            .iter()
            .flat_map(|file| {
                std::iter::once(file.storage.clone())
                    .chain(file.patches.iter().map(|patch| patch.storage.clone()))
            })
            .collect()
    };
    let refs = references(&manifest);
    let mut unreferenced: HashSet<PathBuf> = published
        .into_iter()
        .flat_map(references)
        .filter(|path| !refs.contains(path))
        .map(|path| session_dir.join(path))
        .collect();
    let mut entries = tokio::fs::read_dir(&live).await?;
    while let Some(entry) = entries.next_entry().await? {
        ensure!(!cancel.is_cancelled(), SyncCancelled);
        let relative =
            PathBuf::from(mj_core::config::SESSION_MIRROR_LIVE_DIR).join(entry.file_name());
        if !refs.contains(&relative) && entry.file_type().await?.is_file() {
            unreferenced.insert(entry.path());
        }
    }
    Ok(BuiltGeneration {
        build_dir: build,
        manifest,
        unreferenced: unreferenced.into_iter().collect(),
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    struct MirrorDir {
        _temp: tempfile::TempDir,
        path: PathBuf,
    }
    impl MirrorDir {
        fn path(&self) -> &Path {
            &self.path
        }
    }
    fn mirror_dir() -> MirrorDir {
        let temp = tempfile::tempdir().unwrap();
        let path = temp.path().join("session-mirrors").join("session");
        std::fs::create_dir_all(&path).unwrap();
        MirrorDir { _temp: temp, path }
    }
    struct Source(Vec<u8>);
    impl SyncByteSource for Source {
        fn read<'a>(
            &'a mut self,
            _: &'a str,
            offset: u64,
            len: u64,
        ) -> Pin<Box<dyn Future<Output = Result<Vec<u8>>> + Send + 'a>> {
            Box::pin(async move { Ok(self.0[offset as usize..(offset + len) as usize].to_vec()) })
        }
    }
    fn answer(delta: SyncFileDelta, sync_type: SyncType) -> PrepareSyncAnswer {
        PrepareSyncAnswer {
            files: vec![SyncFile {
                path: "native/test".into(),
                sync_type,
                inode: Some("inode".into()),
                delta,
            }],
            worker_fields_ordinal: 1,
            git: vec![RepositoryGitCapture {
                id: String::new(),
                capture: GitCapture::Borrowed,
            }],
            capture_time: chrono::Utc::now(),
            checkpoint_time: None,
            primary_id: String::new(),
        }
    }
    fn digest(data: &[u8]) -> String {
        mj_core::hex::lower_hex(Sha256::digest(data))
    }
    async fn whole(dir: &Path, data: &[u8], published: Option<&Manifest>) -> BuiltGeneration {
        materialize_generation(
            dir,
            published,
            &answer(
                SyncFileDelta::Whole {
                    len: data.len() as u64,
                    sha256: digest(data),
                },
                SyncType::AppendLog,
            ),
            "test".into(),
            &mut Source(data.to_vec()),
            &CancellationToken::new(),
        )
        .await
        .unwrap()
    }
    #[tokio::test]
    async fn live_sync_publishes_native_only_generation() {
        let dir = mirror_dir();
        let data = b"worker fields";
        let mut request = answer(
            SyncFileDelta::Whole {
                len: data.len() as u64,
                sha256: digest(data),
            },
            SyncType::WholeFile,
        );
        request.files[0].path = "fields.json".into();
        request.git.clear();
        let generation = materialize_generation(
            dir.path(),
            None,
            &request,
            "test".into(),
            &mut Source(data.to_vec()),
            &CancellationToken::new(),
        )
        .await
        .unwrap();
        assert!(generation.manifest.repositories_covered.is_empty());
        assert!(generation.manifest.git_ordinal.is_none());
        assert_eq!(generation.manifest.files.len(), 1);
        assert_eq!(generation.manifest.files[0].path, "fields.json");
    }
    #[tokio::test]
    async fn live_sync_first_generation_syncs_ancestor_entries() {
        let data = tempfile::tempdir().unwrap();
        let root = data.path().join("session-mirrors");
        let session = root.join("session");
        SYNCED_DIRS
            .scope(std::cell::RefCell::new(Vec::new()), async {
                let _generation = whole(&session, b"data", None).await;
                SYNCED_DIRS.with(|dirs| {
                    let dirs = dirs.borrow();
                    assert!(dirs.contains(&session));
                    assert!(dirs.contains(&root));
                    assert!(dirs.contains(&data.path().to_owned()));
                });
            })
            .await;
    }

    #[tokio::test]
    async fn live_sync_inheritance_never_crosses_newer_checkpoint() {
        let dir = mirror_dir();
        let metadata = |notice: &str| {
            serde_json::to_vec(&mj_core::archive::WorkspaceSnapshotMetadata {
                origin_url: None,
                object_format: "sha1".into(),
                notices: vec![notice.into()],
                head: mj_core::archive::SnapshotHead::Detached("abc".into()),
                refs: Default::default(),
                branch_tracking: Default::default(),
                stash: vec![],
                working_state: None,
                working_state_skipped: false,
                has_uncommitted_state: false,
                worktrees: vec![],
                initialized_submodules: vec![],
                index_gitlinks: vec![],
                remote_refs_stale: false,
                prerequisites: vec![],
                history_cutoff: false,
            })
            .unwrap()
        };
        let old_bytes = metadata("old");
        let new_bytes = metadata("new");
        let git_file = |path: &str, bytes: &[u8]| SyncFile {
            path: path.into(),
            sync_type: SyncType::WholeFile,
            inode: None,
            delta: SyncFileDelta::Whole {
                len: bytes.len() as u64,
                sha256: digest(bytes),
            },
        };
        let first = PrepareSyncAnswer {
            files: vec![
                git_file("git/primary/metadata.json", &old_bytes),
                git_file("git/second/metadata.json", &old_bytes),
                git_file("git/primary/checkout.json", &old_bytes),
                git_file("git/second/checkout.json", &old_bytes),
                git_file("git/second/pack", &old_bytes),
            ],
            worker_fields_ordinal: 10,
            git: ["primary", "second"]
                .into_iter()
                .map(|id| RepositoryGitCapture {
                    id: id.into(),
                    capture: GitCapture::Captured,
                })
                .collect(),
            capture_time: chrono::Utc::now(),
            checkpoint_time: None,
            primary_id: "primary".into(),
        };
        let old = materialize_generation(
            dir.path(),
            None,
            &first,
            "test".into(),
            &mut Source(old_bytes.clone()),
            &CancellationToken::new(),
        )
        .await
        .unwrap();
        let history = PrepareSyncAnswer {
            files: vec![],
            worker_fields_ordinal: 11,
            git: vec![],
            capture_time: chrono::Utc::now(),
            checkpoint_time: None,
            primary_id: String::new(),
        };
        let native = materialize_generation_with_intent(
            dir.path(),
            Some(&old.manifest),
            &history,
            "suspend".into(),
            &mut Source(vec![]),
            &CancellationToken::new(),
            true,
        )
        .await
        .unwrap();
        assert!(native.manifest.history_only);
        assert!(
            native
                .manifest
                .files
                .iter()
                .all(|file| !file.path.starts_with("git/"))
        );
        assert!(native.manifest.repositories_covered.is_empty());
        assert!(native.manifest.git_ordinals.is_empty());
        assert!(native.manifest.git_ordinal.is_none());
        let mut second = PrepareSyncAnswer {
            files: vec![
                git_file("git/primary/metadata.json", &new_bytes),
                git_file("git/primary/checkout.json", &new_bytes),
            ],
            worker_fields_ordinal: 20,
            git: vec![
                RepositoryGitCapture {
                    id: "primary".into(),
                    capture: GitCapture::Captured,
                },
                RepositoryGitCapture {
                    id: "second".into(),
                    capture: GitCapture::Failed {
                        error: "injected".into(),
                    },
                },
            ],
            capture_time: chrono::Utc::now(),
            checkpoint_time: None,
            primary_id: "primary".into(),
        };
        let next = materialize_generation(
            dir.path(),
            Some(&old.manifest),
            &second,
            "test".into(),
            &mut Source(new_bytes.clone()),
            &CancellationToken::new(),
        )
        .await
        .unwrap();
        assert_eq!(
            next.manifest.repositories_covered,
            vec!["primary", "second"]
        );
        assert_eq!(next.manifest.git_ordinals["primary"], 20);
        assert_eq!(next.manifest.git_ordinals["second"], 10);
        for name in ["checkout.json", "pack"] {
            let path = format!("git/second/{name}");
            let file = next
                .manifest
                .files
                .iter()
                .find(|file| file.path == path)
                .unwrap();
            assert_eq!(
                std::fs::read(dir.path().join(&file.storage)).unwrap(),
                old_bytes
            );
        }
        assert_eq!(
            next.manifest.git_capture_times.as_ref().unwrap()["second"],
            old.manifest.git_capture_times.as_ref().unwrap()["second"]
        );
        second.checkpoint_time =
            Some((first.capture_time + chrono::Duration::seconds(1)).fixed_offset());
        let fenced = materialize_generation(
            dir.path(),
            Some(&old.manifest),
            &second,
            "test".into(),
            &mut Source(new_bytes.clone()),
            &CancellationToken::new(),
        )
        .await
        .unwrap();
        assert_eq!(fenced.manifest.repositories_covered, vec!["primary"]);
        assert!(
            !fenced
                .manifest
                .files
                .iter()
                .any(|file| file.path.starts_with("git/second/"))
        );
        assert!(!fenced.manifest.git_ordinals.contains_key("second"));
        let inherited = next
            .manifest
            .files
            .iter()
            .find(|file| file.path == "git/second/metadata.json")
            .unwrap();
        assert_eq!(
            std::fs::read(dir.path().join(&inherited.storage)).unwrap(),
            old_bytes
        );
    }

    #[tokio::test]
    async fn live_sync_materialize_append_and_fallback() {
        let dir = mirror_dir();
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt as _;
            let live = dir.path().join(mj_core::config::SESSION_MIRROR_LIVE_DIR);
            std::fs::create_dir_all(&live).unwrap();
            for path in [dir.path().parent().unwrap(), dir.path(), live.as_path()] {
                std::fs::set_permissions(path, std::fs::Permissions::from_mode(0o777)).unwrap();
            }
        }
        let old = whole(dir.path(), b"before", None).await;
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt as _;
            let live = dir.path().join(mj_core::config::SESSION_MIRROR_LIVE_DIR);
            for path in [dir.path().parent().unwrap(), dir.path(), live.as_path()] {
                assert_eq!(
                    std::fs::metadata(path).unwrap().permissions().mode() & 0o777,
                    0o700
                );
            }
            assert_eq!(
                std::fs::metadata(dir.path().join(&old.manifest.files[0].storage))
                    .unwrap()
                    .permissions()
                    .mode()
                    & 0o777,
                0o600
            );
        }
        let append = answer(
            SyncFileDelta::Append {
                from: 6,
                to: 12,
                range_sha256: digest(b" after"),
            },
            SyncType::AppendLog,
        );
        let next = materialize_generation(
            dir.path(),
            Some(&old.manifest),
            &append,
            "test".into(),
            &mut Source(b"before after".to_vec()),
            &CancellationToken::new(),
        )
        .await
        .unwrap();
        let bytes = tokio::fs::read(dir.path().join(&old.manifest.files[0].storage))
            .await
            .unwrap();
        assert_eq!(&bytes[..old.manifest.files[0].len as usize], b"before");
        let replacement = whole(dir.path(), b"replacement", Some(&next.manifest)).await;
        assert_ne!(
            replacement.manifest.files[0].storage,
            old.manifest.files[0].storage
        );
        assert_eq!(
            tokio::fs::read(dir.path().join(&old.manifest.files[0].storage))
                .await
                .unwrap(),
            b"before after"
        );
        assert_eq!(
            known_files(Some(&next.manifest))[0].state,
            KnownFileState::Append {
                len: 12,
                tail_sha256: digest(b"before after")
            }
        );
    }
    #[tokio::test]
    async fn live_sync_materialize_append_reads_only_changed_chunks() {
        let dir = mirror_dir();
        let mut data = vec![42; CHUNK as usize * 8 + 12_345];
        let old = whole(dir.path(), &data, None).await;
        let offset = data.len();
        data.extend(vec![17; CHUNK as usize + 91]);
        let delta = answer(
            SyncFileDelta::Append {
                from: offset as u64,
                to: data.len() as u64,
                range_sha256: digest(&data[offset..]),
            },
            SyncType::AppendLog,
        );
        LOG_HASH_READ_BYTES
            .scope(std::cell::Cell::new(0), async {
                let next = materialize_generation(
                    dir.path(),
                    Some(&old.manifest),
                    &delta,
                    "test".into(),
                    &mut Source(data.clone()),
                    &CancellationToken::new(),
                )
                .await
                .unwrap();
                let read = LOG_HASH_READ_BYTES.with(std::cell::Cell::get);
                assert!(
                    read <= CHUNK + (data.len() - offset) as u64 + 64 * 1024,
                    "read {read} bytes"
                );
                let file = &next.manifest.files[0];
                let expected: Vec<_> = data.chunks(CHUNK as usize).map(digest).collect();
                assert_eq!(file.chunk_hashes, expected);
                assert_eq!(
                    file.tail_sha256.as_deref(),
                    Some(digest(&data[data.len() - 65536..]).as_str())
                );
            })
            .await;
    }
    #[tokio::test]
    async fn live_sync_materialize_tail_crosses_chunk_boundary() {
        let dir = mirror_dir();
        let mut data = vec![5; CHUNK as usize * 2];
        let old = whole(dir.path(), &data, None).await;
        data.extend_from_slice(b"new");
        let delta = answer(
            SyncFileDelta::Append {
                from: CHUNK * 2,
                to: data.len() as u64,
                range_sha256: digest(b"new"),
            },
            SyncType::AppendLog,
        );
        let next = materialize_generation(
            dir.path(),
            Some(&old.manifest),
            &delta,
            "test".into(),
            &mut Source(data.clone()),
            &CancellationToken::new(),
        )
        .await
        .unwrap();
        assert_eq!(
            next.manifest.files[0].chunk_hashes,
            data.chunks(CHUNK as usize).map(digest).collect::<Vec<_>>()
        );
        assert_eq!(
            next.manifest.files[0].tail_sha256.as_deref(),
            Some(digest(&data[data.len() - 65536..]).as_str())
        );
    }
    #[tokio::test]
    async fn live_sync_materialize_hash_mismatch_and_large_append() {
        let dir = mirror_dir();
        let old = whole(dir.path(), b"start", None).await;
        let bytes = vec![b'x'; 2_500_000];
        let mut data = b"start".to_vec();
        data.extend(&bytes);
        let mut delta = answer(
            SyncFileDelta::Append {
                from: 5,
                to: data.len() as u64,
                range_sha256: digest(b"wrong"),
            },
            SyncType::AppendLog,
        );
        assert!(
            materialize_generation(
                dir.path(),
                Some(&old.manifest),
                &delta,
                "test".into(),
                &mut Source(data.clone()),
                &CancellationToken::new(),
            )
            .await
            .is_err()
        );
        assert_eq!(
            tokio::fs::read(dir.path().join(&old.manifest.files[0].storage))
                .await
                .unwrap(),
            b"start"
        );
        delta.files[0].delta = SyncFileDelta::Append {
            from: 5,
            to: data.len() as u64,
            range_sha256: digest(&bytes),
        };
        let next = materialize_generation(
            dir.path(),
            Some(&old.manifest),
            &delta,
            "test".into(),
            &mut Source(data.clone()),
            &CancellationToken::new(),
        )
        .await
        .unwrap();
        assert_eq!(
            tokio::fs::read(dir.path().join(&next.manifest.files[0].storage))
                .await
                .unwrap(),
            data
        );
    }
    #[tokio::test]
    async fn live_sync_materialize_cancellation_between_chunks() {
        struct CancellingSource(CancellationToken);
        impl SyncByteSource for CancellingSource {
            fn read<'a>(
                &'a mut self,
                _: &'a str,
                _: u64,
                len: u64,
            ) -> Pin<Box<dyn Future<Output = Result<Vec<u8>>> + Send + 'a>> {
                Box::pin(async move {
                    self.0.cancel();
                    Ok(vec![0; len as usize])
                })
            }
        }
        let dir = mirror_dir();
        let old = whole(dir.path(), b"published", None).await;
        let slot = std::sync::Arc::new(mj_core::recovery_gate::ProjectMemorySyncSlot::default());
        let (guard, token) = slot.start_turn().unwrap();
        let data = vec![0; CHUNK as usize + 1];
        let request = answer(
            SyncFileDelta::Whole {
                len: data.len() as u64,
                sha256: digest(&data),
            },
            SyncType::WholeFile,
        );
        assert!(
            tokio::time::timeout(
                std::time::Duration::from_secs(2),
                materialize_generation(
                    dir.path(),
                    Some(&old.manifest),
                    &request,
                    "test".into(),
                    &mut CancellingSource(token.clone()),
                    &token
                )
            )
            .await
            .expect("transfer cancellation should finish promptly")
            .is_err()
        );
        drop(guard);
        assert!(slot.start_turn().is_some());
        assert_eq!(
            std::fs::read_dir(dir.path())
                .unwrap()
                .filter_map(Result::ok)
                .filter(|e| e.file_name().to_string_lossy().starts_with("build-"))
                .count(),
            1
        );
        assert_eq!(
            std::fs::read(dir.path().join(&old.manifest.files[0].storage)).unwrap(),
            b"published"
        );
    }
    #[tokio::test]
    async fn live_sync_failed_transfer_cleans_build() {
        struct FailingSource;
        impl SyncByteSource for FailingSource {
            fn read<'a>(
                &'a mut self,
                _: &'a str,
                offset: u64,
                len: u64,
            ) -> Pin<Box<dyn Future<Output = Result<Vec<u8>>> + Send + 'a>> {
                Box::pin(async move {
                    if offset > 0 {
                        anyhow::bail!("injected disconnect");
                    }
                    Ok(vec![0; len as usize])
                })
            }
        }
        let dir = mirror_dir();
        let old = whole(dir.path(), b"published", None).await;
        let request = answer(
            SyncFileDelta::Whole {
                len: CHUNK + 1,
                sha256: digest(&vec![0; CHUNK as usize + 1]),
            },
            SyncType::WholeFile,
        );
        assert!(
            materialize_generation(
                dir.path(),
                Some(&old.manifest),
                &request,
                "test".into(),
                &mut FailingSource,
                &CancellationToken::new()
            )
            .await
            .is_err()
        );
        assert_eq!(
            std::fs::read_dir(dir.path())
                .unwrap()
                .filter_map(Result::ok)
                .filter(|e| e.file_name().to_string_lossy().starts_with("build-"))
                .count(),
            1
        );
        assert_eq!(
            std::fs::read(dir.path().join(&old.manifest.files[0].storage)).unwrap(),
            b"published"
        );
    }
    #[tokio::test]
    async fn live_sync_materialize_recovers_unpublished_tail() {
        let dir = mirror_dir();
        let old = whole(dir.path(), b"start", None).await;
        let path = dir.path().join(&old.manifest.files[0].storage);
        let mut file = tokio::fs::OpenOptions::new()
            .append(true)
            .open(&path)
            .await
            .unwrap();
        file.write_all(b"unpublished").await.unwrap();
        file.sync_all().await.unwrap();
        let mut reader = open_published_file(dir.path(), &old.manifest.files[0])
            .await
            .unwrap();
        let mut prefix = Vec::new();
        reader.read_to_end(&mut prefix).await.unwrap();
        assert_eq!(prefix, b"start");
        let delta = answer(
            SyncFileDelta::Append {
                from: 5,
                to: 9,
                range_sha256: digest(b" new"),
            },
            SyncType::AppendLog,
        );
        materialize_generation(
            dir.path(),
            Some(&old.manifest),
            &delta,
            "test".into(),
            &mut Source(b"start new".to_vec()),
            &CancellationToken::new(),
        )
        .await
        .unwrap();
        assert_eq!(tokio::fs::read(path).await.unwrap(), b"start new");
    }
    #[tokio::test]
    async fn live_sync_sqlite_page_size_change_rebuilds_base() {
        let dir = mirror_dir();
        let db = dir.path().join("source.db");
        let conn = rusqlite::Connection::open(&db).unwrap();
        conn.execute_batch("PRAGMA page_size=4096; CREATE TABLE items(value TEXT); INSERT INTO items VALUES ('before');").unwrap();
        let original = std::fs::read(&db).unwrap();
        let make = |bytes: &[u8], size: u32, changed: Vec<u32>| {
            answer(
                SyncFileDelta::Pages {
                    page_size: size,
                    page_count: bytes.len() as u32 / size,
                    changed,
                },
                SyncType::SqlitePages,
            )
        };
        let first = materialize_generation(
            dir.path(),
            None,
            &make(&original, 4096, (0..original.len() as u32 / 4096).collect()),
            "test".into(),
            &mut Source(original.clone()),
            &CancellationToken::new(),
        )
        .await
        .unwrap();
        conn.execute_batch("PRAGMA page_size=32768; VACUUM; UPDATE items SET value='after';")
            .unwrap();
        let rebuilt = std::fs::read(&db).unwrap();
        let count = rebuilt.len() as u32 / 32768;
        assert!(
            materialize_generation(
                dir.path(),
                Some(&first.manifest),
                &make(&rebuilt, 32768, vec![]),
                "test".into(),
                &mut Source(rebuilt.clone()),
                &CancellationToken::new()
            )
            .await
            .is_err()
        );
        let next = materialize_generation(
            dir.path(),
            Some(&first.manifest),
            &make(&rebuilt, 32768, (0..count).rev().collect()),
            "test".into(),
            &mut Source(rebuilt.clone()),
            &CancellationToken::new(),
        )
        .await
        .unwrap();
        let file = &next.manifest.files[0];
        assert!(file.patches.is_empty());
        assert_eq!(
            file.page_hashes,
            rebuilt.chunks(32768).map(digest).collect::<Vec<_>>()
        );
        let copy = rusqlite::Connection::open(dir.path().join(&file.storage)).unwrap();
        let value: String = copy
            .query_row("SELECT value FROM items", [], |row| row.get(0))
            .unwrap();
        assert_eq!(value, "after");
    }
    #[tokio::test]
    async fn live_sync_materialize_sqlite_pages() {
        let dir = mirror_dir();
        let db = dir.path().join("source.db");
        let conn = rusqlite::Connection::open(&db).unwrap();
        conn.execute_batch("CREATE TABLE items(value TEXT); INSERT INTO items VALUES ('first'); CREATE TABLE pad(value BLOB); INSERT INTO pad VALUES (zeroblob(100000));")
            .unwrap();
        let data = std::fs::read(&db).unwrap();
        let page_size = u16::from_be_bytes([data[16], data[17]]) as u32;
        let count = data.len() as u32 / page_size;
        let delta = |changed| {
            answer(
                SyncFileDelta::Pages {
                    page_size,
                    page_count: count,
                    changed,
                },
                SyncType::SqlitePages,
            )
        };
        let first = materialize_generation(
            dir.path(),
            None,
            &delta((0..count).collect()),
            "test".into(),
            &mut Source(data.clone()),
            &CancellationToken::new(),
        )
        .await
        .unwrap();
        conn.execute("UPDATE items SET value='second'", []).unwrap();
        let updated = std::fs::read(&db).unwrap();
        let changed = (0..count)
            .filter(|p| {
                let i = *p as usize * page_size as usize;
                data[i..i + page_size as usize] != updated[i..i + page_size as usize]
            })
            .collect();
        let second = materialize_generation(
            dir.path(),
            Some(&first.manifest),
            &delta(changed),
            "test".into(),
            &mut Source(updated),
            &CancellationToken::new(),
        )
        .await
        .unwrap();
        assert!(!second.manifest.files[0].patches.is_empty());
        let patch = &second.manifest.files[0].patches[0];
        assert_eq!(
            tokio::fs::metadata(dir.path().join(&patch.storage))
                .await
                .unwrap()
                .len(),
            patch.data_offset + patch.pages.len() as u64 * u64::from(page_size)
        );
        let second_bytes = std::fs::read(&db).unwrap();
        conn.execute("UPDATE items SET value='third'", []).unwrap();
        let third_bytes = std::fs::read(&db).unwrap();
        let changed_again = (0..count)
            .filter(|p| {
                let i = *p as usize * page_size as usize;
                second_bytes[i..i + page_size as usize] != third_bytes[i..i + page_size as usize]
            })
            .collect();
        let third = materialize_generation(
            dir.path(),
            Some(&second.manifest),
            &delta(changed_again),
            "test".into(),
            &mut Source(third_bytes.clone()),
            &CancellationToken::new(),
        )
        .await
        .unwrap();
        assert_eq!(third.manifest.files[0].patches.len(), 2);
        assert_eq!(
            third.manifest.files[0].page_hashes,
            third_bytes
                .chunks(page_size as usize)
                .map(digest)
                .collect::<Vec<_>>()
        );
        let fourth = materialize_generation(
            dir.path(),
            Some(&third.manifest),
            &delta((0..count).collect()),
            "test".into(),
            &mut Source(third_bytes.clone()),
            &CancellationToken::new(),
        )
        .await
        .unwrap();
        assert!(
            fourth.manifest.files[0].patches.is_empty(),
            "patches should compact when larger than the base"
        );
        for (number, (generation, expected, bytes_expected)) in [
            (&first, "first", &data),
            (&second, "second", &second_bytes),
            (&third, "third", &third_bytes),
            (&fourth, "third", &third_bytes),
        ]
        .into_iter()
        .enumerate()
        {
            let mut input = open_published_file(dir.path(), &generation.manifest.files[0])
                .await
                .unwrap();
            let mut bytes = Vec::new();
            input.read_to_end(&mut bytes).await.unwrap();
            assert_eq!(&bytes, bytes_expected);
            let copy_path = dir.path().join(format!("query-{number}.db"));
            std::fs::write(&copy_path, bytes).unwrap();
            let copy = rusqlite::Connection::open(copy_path).unwrap();
            let value: String = copy
                .query_row("SELECT value FROM items", [], |row| row.get(0))
                .unwrap();
            assert_eq!(value, expected);
        }
    }
}
