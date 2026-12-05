//! Persisted session mirror format and bounded logical-file reader.
use anyhow::{Context, Result, ensure};
use mj_core::relay::protocol::{GitCapture, KnownFile, KnownFileState, SyncType};
use serde::{Deserialize, Serialize};
use std::{
    io::{Read, Seek, SeekFrom},
    path::{Path, PathBuf},
};

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct Manifest {
    pub files: Vec<ManifestFile>,
    /// Older manifests covered only the primary repository.
    #[serde(default)]
    pub repositories_covered: Vec<String>,
    #[serde(default)]
    pub primary_repository: Option<String>,
    pub worker_fields_ordinal: u64,
    pub trigger: String,
    pub git: GitCapture,
    pub git_ordinal: Option<u64>,
    #[serde(default)]
    pub git_ordinals: std::collections::BTreeMap<String, u64>,
    #[serde(default, skip_serializing_if = "std::collections::BTreeMap::is_empty")]
    pub retained_checkouts: std::collections::BTreeMap<String, PathBuf>,
    /// Capture times remain unchanged when Git parts are inherited. None denotes a legacy manifest.
    #[serde(default)]
    pub git_capture_times: Option<std::collections::BTreeMap<String, String>>,
    /// This generation contains only native session history, with no Git capture.
    #[serde(default)]
    pub history_only: bool,
    pub git_notices: Vec<String>,
}
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct ManifestFile {
    pub path: String,
    pub sync_type: SyncType,
    pub inode: Option<String>,
    /// Relative to the session mirror directory.
    pub storage: PathBuf,
    pub len: u64,
    /// Whole-file hash for immutable files; append logs use chunk_hashes.
    pub sha256: Option<String>,
    pub chunk_hashes: Vec<String>,
    pub tail_sha256: Option<String>,
    pub page_size: Option<u32>,
    pub page_hashes: Vec<String>,
    pub patches: Vec<SqlitePatch>,
}
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct SqlitePatch {
    pub storage: PathBuf,
    pub pages: Vec<u32>,
    pub page_count: u32,
    pub data_offset: u64,
}
pub fn known_files(published: Option<&Manifest>) -> Vec<KnownFile> {
    published
        .into_iter()
        .flat_map(|m| &m.files)
        .map(|f| KnownFile {
            path: f.path.clone(),
            sync_type: f.sync_type,
            inode: f.inode.clone(),
            state: match f.sync_type {
                SyncType::AppendLog | SyncType::CompressedAppendLog => KnownFileState::Append {
                    len: f.len,
                    tail_sha256: f.tail_sha256.clone().expect("append log has a tail hash"),
                },
                SyncType::WholeFile => KnownFileState::Whole {
                    sha256: f.sha256.clone().expect("whole file has a hash"),
                },
                SyncType::SqlitePages => KnownFileState::Pages {
                    page_size: f.page_size.expect("SQLite manifest has a page size"),
                    page_hashes: f.page_hashes.clone(),
                },
            },
        })
        .collect()
}

/// Open the logical file, limited to the length recorded by the manifest.
pub fn open_published_file(
    session_dir: &Path,
    file: &ManifestFile,
) -> Result<Box<dyn Read + Send>> {
    mj_core::archive::archive_path_text(&file.storage)?;
    for patch in &file.patches {
        mj_core::archive::archive_path_text(&patch.storage)?;
    }
    if file.sync_type != SyncType::SqlitePages {
        return Ok(Box::new(
            std::fs::File::open(session_dir.join(&file.storage))?.take(file.len),
        ));
    }
    let size = u64::from(file.page_size.context("SQLite page size missing")?);
    ensure!(size != 0, "SQLite page size is zero");
    let mut sources = vec![session_dir.join(&file.storage)];
    let base_pages = std::fs::metadata(&sources[0])?.len() / size;
    let mut pages: Vec<Option<(usize, u64)>> =
        (0..base_pages).map(|n| Some((0, n * size))).collect();
    for patch in &file.patches {
        sources.push(session_dir.join(&patch.storage));
        pages.resize(patch.page_count as usize, None);
        for (offset, page) in patch.pages.iter().enumerate() {
            *pages
                .get_mut(*page as usize)
                .context("SQLite patch page out of bounds")? =
                Some((sources.len() - 1, patch.data_offset + offset as u64 * size));
        }
    }
    ensure!(
        pages.len() as u64 * size == file.len && pages.iter().all(Option::is_some),
        "incomplete SQLite page layers"
    );
    Ok(Box::new(PageReader {
        sources,
        pages,
        page_size: size,
        position: 0,
        current: None,
    }))
}

/// Verify the logical bytes and paths recorded by a published generation.
pub fn validate_published_files(session_dir: &Path, manifest: &Manifest) -> Result<()> {
    use sha2::{Digest, Sha256};
    let mut paths = std::collections::HashSet::new();
    for file in &manifest.files {
        mj_core::archive::archive_path_text(Path::new(&file.path))?;
        ensure!(
            paths.insert(&file.path),
            "duplicate mirror path '{}'",
            file.path
        );
        let mut reader = open_published_file(session_dir, file)?;
        let unit = match file.sync_type {
            SyncType::AppendLog | SyncType::CompressedAppendLog => 1024 * 1024,
            SyncType::SqlitePages => file.page_size.context("SQLite page size missing")? as usize,
            SyncType::WholeFile => 64 * 1024,
        };
        ensure!(unit > 0 && unit <= 1024 * 1024, "invalid mirror hash unit");
        let mut buf = vec![0; unit];
        let mut remaining = file.len;
        let mut whole = Sha256::new();
        let mut index = 0;
        while remaining > 0 {
            let count = remaining.min(unit as u64) as usize;
            reader.read_exact(&mut buf[..count])?;
            whole.update(&buf[..count]);
            let expected = match file.sync_type {
                SyncType::AppendLog | SyncType::CompressedAppendLog => file.chunk_hashes.get(index),
                SyncType::SqlitePages => file.page_hashes.get(index),
                SyncType::WholeFile => None,
            };
            if file.sync_type != SyncType::WholeFile {
                ensure!(
                    expected == Some(&mj_core::hex::lower_hex(Sha256::digest(&buf[..count]))),
                    "mirror hash mismatch for '{}'",
                    file.path
                );
            }
            remaining -= count as u64;
            index += 1;
        }
        match file.sync_type {
            SyncType::WholeFile => ensure!(
                file.sha256.as_ref() == Some(&mj_core::hex::lower_hex(whole.finalize())),
                "mirror hash mismatch for '{}'",
                file.path
            ),
            SyncType::AppendLog | SyncType::CompressedAppendLog => ensure!(
                index == file.chunk_hashes.len(),
                "invalid mirror chunk count"
            ),
            SyncType::SqlitePages => {
                ensure!(index == file.page_hashes.len(), "invalid mirror page count")
            }
        }
    }
    Ok(())
}

struct PageReader {
    sources: Vec<PathBuf>,
    pages: Vec<Option<(usize, u64)>>,
    page_size: u64,
    position: u64,
    current: Option<(usize, std::fs::File)>,
}
impl Read for PageReader {
    fn read(&mut self, buf: &mut [u8]) -> std::io::Result<usize> {
        if buf.is_empty() || self.position == self.pages.len() as u64 * self.page_size {
            return Ok(0);
        }
        let mut written = 0;
        while written < buf.len() && self.position < self.pages.len() as u64 * self.page_size {
            let index = (self.position / self.page_size) as usize;
            let within = self.position % self.page_size;
            let (source, offset) = self.pages[index].expect("validated SQLite page map");
            if self.current.as_ref().is_none_or(|(id, _)| *id != source) {
                self.current = Some((source, std::fs::File::open(&self.sources[source])?));
            }
            let input = &mut self.current.as_mut().expect("file was opened").1;
            input.seek(SeekFrom::Start(offset + within))?;
            let count = (buf.len() - written).min((self.page_size - within) as usize);
            input.read_exact(&mut buf[written..written + count])?;
            self.position += count as u64;
            written += count;
        }
        Ok(written)
    }
}

/// An archive and its staging files, removed when the restore finishes.
#[derive(Debug)]
pub struct TransientArchive {
    pub path: PathBuf,
    pub sha256: String,
    pub manifest: crate::archive::ArchiveManifest,
    _directory: tempfile::TempDir,
}

/// Identify a Git part, including the previously supported primary-only layout.
pub fn git_part<'a>(path: &'a str, primary: &'a str) -> Option<(&'a str, &'a str)> {
    let parts: Vec<_> = path.strip_prefix("git/")?.split('/').collect();
    match parts.as_slice() {
        [name @ ("metadata.json" | "checkout.json" | "pack")] => Some((primary, *name)),
        [id, name @ ("metadata.json" | "checkout.json" | "pack")] => Some((*id, *name)),
        _ => None,
    }
}

/// A published generation whose files were verified under its owner's sync slot.
#[derive(Clone)]
pub struct VerifiedPublishedMirror {
    directory: PathBuf,
    manifest: Manifest,
}

impl VerifiedPublishedMirror {
    pub fn verify(directory: PathBuf, manifest: Manifest) -> Result<Self> {
        validate_published_files(&directory, &manifest)?;
        Ok(Self {
            directory,
            manifest,
        })
    }

    pub fn retain_files(&mut self, keep: impl FnMut(&ManifestFile) -> bool) {
        self.manifest.files.retain(keep);
    }

    pub fn retain_repositories(&mut self, primary: &str, keep: impl Fn(&str) -> bool) {
        self.manifest.files.retain(|file| {
            if file.path.starts_with("git/") {
                git_part(&file.path, primary).is_some_and(|(id, _)| keep(id))
            } else {
                true
            }
        });
        self.manifest.repositories_covered.retain(|id| keep(id));
        self.manifest
            .retained_checkouts
            .retain(|id, _| keep(if id.is_empty() { primary } else { id }));
        self.manifest
            .git_ordinals
            .retain(|id, _| keep(if id.is_empty() { primary } else { id }));
        if let Some(times) = &mut self.manifest.git_capture_times {
            times.retain(|id, _| keep(if id.is_empty() { primary } else { id }));
        }
    }

    pub fn manifest(&self) -> &Manifest {
        &self.manifest
    }
}

/// Synthesize from files already verified while the publication slot is held.
#[allow(clippy::too_many_arguments)]
pub fn synthesize_verified_mirror_archive(
    verified: &VerifiedPublishedMirror,
    canonical: mj_core::archive::CanonicalSessionSnapshot,
    session: mj_core::archive::SessionManifest,
    target: mj_core::archive::TargetManifest,
    bundle: mj_core::archive::BundleManifest,
    repository_templates: Vec<mj_core::archive::RepositoryMetadata>,
    repository_id_mapping: Option<(&str, &str)>,
    out_dir: &Path,
) -> Result<TransientArchive> {
    synthesize_mirror_archive_inner(
        &verified.directory,
        &verified.manifest,
        canonical,
        session,
        target,
        bundle,
        repository_templates,
        repository_id_mapping,
        out_dir,
    )
}

/// Synthesize the existing archive format from a published generation.
#[allow(clippy::too_many_arguments)]
pub fn synthesize_mirror_archive(
    session_mirror_dir: &Path,
    manifest: &Manifest,
    canonical: mj_core::archive::CanonicalSessionSnapshot,
    session: mj_core::archive::SessionManifest,
    target: mj_core::archive::TargetManifest,
    bundle: mj_core::archive::BundleManifest,
    repository_templates: Vec<mj_core::archive::RepositoryMetadata>,
    repository_id_mapping: Option<(&str, &str)>,
    out_dir: &Path,
) -> Result<TransientArchive> {
    validate_published_files(session_mirror_dir, manifest)?;
    synthesize_mirror_archive_inner(
        session_mirror_dir,
        manifest,
        canonical,
        session,
        target,
        bundle,
        repository_templates,
        repository_id_mapping,
        out_dir,
    )
}

#[allow(clippy::too_many_arguments)]
fn synthesize_mirror_archive_inner(
    session_mirror_dir: &Path,
    manifest: &Manifest,
    canonical: mj_core::archive::CanonicalSessionSnapshot,
    session: mj_core::archive::SessionManifest,
    target: mj_core::archive::TargetManifest,
    bundle: mj_core::archive::BundleManifest,
    repository_templates: Vec<mj_core::archive::RepositoryMetadata>,
    repository_id_mapping: Option<(&str, &str)>,
    out_dir: &Path,
) -> Result<TransientArchive> {
    use crate::archive::{NativeArtifact, NativeArtifactData, RepositorySnapshot, StagedPayload};
    use mj_core::relay::LIVE_SYNC_NATIVE_PREFIX;
    std::fs::create_dir_all(out_dir)?;
    let directory = tempfile::Builder::new()
        .prefix("mirror-")
        .tempdir_in(out_dir)?;
    let mut native = Vec::new();
    #[derive(Default)]
    struct GitFiles {
        metadata: Option<PathBuf>,
        checkout: Option<PathBuf>,
        pack: Option<PathBuf>,
    }
    let mut git = std::collections::BTreeMap::<String, GitFiles>::new();
    for (index, file) in manifest.files.iter().enumerate() {
        let is_native = file.path.starts_with(LIVE_SYNC_NATIVE_PREFIX);
        let source_primary = manifest
            .primary_repository
            .as_deref()
            .or_else(|| repository_id_mapping.map(|(source, _)| source))
            .unwrap_or(&bundle.primary_repository);
        let git_key = git_part(&file.path, source_primary);
        if !is_native && git_key.is_none() {
            continue;
        }
        let path = directory.path().join(format!("payload-{index}"));
        let mut output = std::fs::File::create(&path)?;
        let copied = std::io::copy(
            &mut open_published_file(session_mirror_dir, file)?,
            &mut output,
        )?;
        ensure!(
            copied == file.len,
            "mirror file '{}' is truncated",
            file.path
        );
        drop(output);
        if is_native {
            match file.sync_type {
                SyncType::AppendLog => crate::live_sync::trim_append_log(&path)?,
                SyncType::CompressedAppendLog => {
                    crate::live_sync::trim_compressed_append_log(&path)?
                }
                SyncType::SqlitePages | SyncType::WholeFile => {}
            }
            native.push(NativeArtifact {
                relative_path: PathBuf::from(
                    file.path
                        .strip_prefix(LIVE_SYNC_NATIVE_PREFIX)
                        .expect("prefix checked"),
                ),
                data: NativeArtifactData::File(path),
                mode: 0o600,
            });
        } else if let Some((id, name)) = git_key {
            let files = git.entry(id.to_owned()).or_default();
            let slot = match name {
                "metadata.json" => &mut files.metadata,
                "checkout.json" => &mut files.checkout,
                "pack" => &mut files.pack,
                _ => unreachable!(),
            };
            ensure!(
                slot.replace(path).is_none(),
                "duplicate mirror Git file {}",
                file.path
            );
        }
    }
    let mut repositories = Vec::new();
    for mut metadata in repository_templates {
        if metadata.review_refs_metadata_only {
            if let Some((source, destination)) = repository_id_mapping
                && metadata.id == source
            {
                metadata.id = destination.to_owned();
            }
            repositories.push(RepositorySnapshot::<StagedPayload> {
                metadata,
                origin_delta_pack: None,
                committed_bundle: StagedPayload::default(),
                staged_patch: StagedPayload::default(),
                unstaged_patch: StagedPayload::default(),
                untracked_tar: StagedPayload::default(),
                operation_payloads: None,
                linked_worktrees: Vec::new(),
            });
            continue;
        }
        if metadata.plain_directory {
            let snapshot = crate::archive::git::collect_plain_directory_snapshot_with(
                &crate::archive::GitCollectionSpec {
                    id: metadata.id,
                    relative_destination: metadata.relative_destination,
                    history: crate::archive::GitHistoryMode::NoBundle,
                    origin_override: None,
                },
            )?;
            repositories.push(snapshot);
            continue;
        }
        #[derive(Deserialize)]
        struct Checkout {
            checkout_subdirectory: Option<PathBuf>,
        }
        let files = git
            .remove(&metadata.id)
            .context("mirror repository Git data missing")?;
        let checkout: Checkout = serde_json::from_reader(std::fs::File::open(
            files
                .checkout
                .context("mirror Git checkout metadata missing")?,
        )?)?;
        if let Some((source, destination)) = repository_id_mapping
            && metadata.id == source
        {
            metadata.id = destination.to_owned();
        }
        metadata.checkout_subdirectory = checkout.checkout_subdirectory;
        let path = files.metadata.context("mirror Git metadata missing")?;
        let workspace: mj_core::archive::WorkspaceSnapshotMetadata =
            serde_json::from_reader(std::fs::File::open(path)?)?;
        metadata.origin = workspace.origin_url.clone().unwrap_or_default();
        metadata.head_commit = workspace.head.commit().to_owned();
        metadata.branch = match &workspace.head {
            mj_core::archive::SnapshotHead::Branch { name, .. } => Some(name.clone()),
            mj_core::archive::SnapshotHead::Detached(_) => None,
        };
        metadata.origin_delta = Some(Box::new(workspace));
        repositories.push(RepositorySnapshot::<StagedPayload> {
            metadata,
            origin_delta_pack: files.pack,
            committed_bundle: StagedPayload::default(),
            staged_patch: StagedPayload::default(),
            unstaged_patch: StagedPayload::default(),
            untracked_tar: StagedPayload::default(),
            operation_payloads: None,
            linked_worktrees: Vec::new(),
        });
    }
    ensure!(git.is_empty(), "mirror has Git data without a repository");
    let path = directory.path().join("archive.hel.zip");
    let (sha256, archive_manifest) = crate::archive::write_archive_hashed_repository_payloads(
        &path,
        &session,
        &target,
        &bundle,
        &canonical,
        &native,
        &repositories,
    )?;
    Ok(TransientArchive {
        path,
        sha256,
        manifest: archive_manifest,
        _directory: directory,
    })
}
