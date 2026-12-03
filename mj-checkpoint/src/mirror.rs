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
    pub worker_fields_ordinal: u64,
    pub trigger: String,
    pub git: GitCapture,
    pub git_ordinal: Option<u64>,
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
