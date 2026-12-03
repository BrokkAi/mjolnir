//! Generic live-sync file deltas. The selector owns harness-specific policy.
use std::fs::{self, File, OpenOptions};
use std::io::{Read, Seek, SeekFrom, Write};
use std::path::{Path, PathBuf};

use anyhow::{Context, Result, ensure};
use mj_core::hex::lower_hex;
use mj_core::relay::{KnownFile, KnownFileState, SyncFile, SyncFileDelta, SyncType};
use sha2::{Digest, Sha256};

pub struct PreparedFile {
    pub file: SyncFile,
    /// The source of bytes for range reads; SQLite pages retain logical offsets.
    pub read_path: PathBuf,
}

fn hash_range(file: &mut File, offset: u64, len: u64) -> Result<String> {
    file.seek(SeekFrom::Start(offset))?;
    let mut input = file.take(len);
    let mut hash = Sha256::new();
    let mut buf = [0u8; 65536];
    let mut remaining = len;
    while remaining > 0 {
        let n = input.read(&mut buf)?;
        ensure!(n > 0, "file shortened while hashing");
        hash.update(&buf[..n]);
        remaining -= n as u64;
    }
    Ok(lower_hex(hash.finalize()))
}

#[cfg(unix)]
fn identity(metadata: &fs::Metadata) -> Option<String> {
    use std::os::unix::fs::MetadataExt;
    Some(format!("{}:{}", metadata.dev(), metadata.ino()))
}
#[cfg(not(unix))]
fn identity(_metadata: &fs::Metadata) -> Option<String> {
    None
}

/// Prepare one selected file. SQLite input is already a consistent staged
/// backup; changed pages are written sparsely at their database offsets.
pub fn prepare_file(
    path: String,
    source: &Path,
    staged: &Path,
    sync_type: SyncType,
    known: Option<&KnownFile>,
) -> Result<PreparedFile> {
    let mut input = mj_core::archive::NativeArtifactData::open_file(source)
        .with_context(|| format!("open {}", source.display()))?;
    let metadata = input.metadata()?;
    ensure!(metadata.is_file(), "sync source is not a file");
    let id = identity(&metadata);
    let known = known.filter(|k| k.path == path && k.sync_type == sync_type);
    let mut read_path = staged.to_path_buf();
    let delta = match sync_type {
        SyncType::AppendLog | SyncType::CompressedAppendLog => {
            let size = metadata.len();
            let matched = match known {
                Some(KnownFile {
                    identity: old_id,
                    state: KnownFileState::Append { len, prefix_sha256 },
                    ..
                }) if id.is_some() && *old_id == id && *len <= size => {
                    hash_range(&mut input, 0, *len)? == *prefix_sha256
                }
                _ => false,
            };
            if matched {
                let Some(KnownFile {
                    state: KnownFileState::Append { len, .. },
                    ..
                }) = known
                else {
                    unreachable!()
                };
                read_path = source.to_path_buf();
                if *len == size {
                    SyncFileDelta::Unchanged
                } else {
                    SyncFileDelta::Append {
                        from: *len,
                        to: size,
                        range_sha256: hash_range(&mut input, *len, size - *len)?,
                    }
                }
            } else {
                stage_whole(&mut input, staged)?
            }
        }
        SyncType::WholeFile => {
            let delta = stage_whole(&mut input, staged)?;
            if let (
                Some(KnownFile {
                    state: KnownFileState::Whole { sha256: old },
                    ..
                }),
                SyncFileDelta::Whole { sha256, .. },
            ) = (known, &delta)
            {
                if old == sha256 {
                    SyncFileDelta::Unchanged
                } else {
                    delta
                }
            } else {
                delta
            }
        }
        SyncType::SqlitePages => {
            let mut header = [0; 100];
            input.read_exact(&mut header)?;
            ensure!(
                &header[..16] == b"SQLite format 3\0",
                "invalid SQLite header"
            );
            let raw = u16::from_be_bytes([header[16], header[17]]);
            let page_size = if raw == 1 { 65536 } else { u32::from(raw) };
            ensure!(
                page_size >= 512 && page_size.is_power_of_two(),
                "invalid SQLite page size"
            );
            ensure!(
                metadata.len() % u64::from(page_size) == 0,
                "partial SQLite page"
            );
            let page_count = u32::try_from(metadata.len() / u64::from(page_size))?;
            let old = match known {
                Some(KnownFile {
                    state:
                        KnownFileState::Pages {
                            page_size: old_size,
                            page_hashes,
                        },
                    ..
                }) if *old_size == page_size => Some(page_hashes),
                _ => None,
            };
            let mut output = File::create(staged)?;
            output.set_len(metadata.len())?;
            input.seek(SeekFrom::Start(0))?;
            let mut page = vec![0; page_size as usize];
            let mut changed = Vec::new();
            for index in 0..page_count {
                input.read_exact(&mut page)?;
                let hash = lower_hex(Sha256::digest(&page));
                if old.and_then(|hashes| hashes.get(index as usize)) != Some(&hash) {
                    output.seek(SeekFrom::Start(u64::from(index) * u64::from(page_size)))?;
                    output.write_all(&page)?;
                    changed.push(index);
                }
            }
            SyncFileDelta::Pages {
                page_size,
                page_count,
                changed,
            }
        }
    };
    Ok(PreparedFile {
        file: SyncFile {
            path,
            sync_type,
            identity: id,
            delta,
        },
        read_path,
    })
}

fn stage_whole(input: &mut File, staged: &Path) -> Result<SyncFileDelta> {
    input.seek(SeekFrom::Start(0))?;
    let mut out = OpenOptions::new()
        .write(true)
        .create_new(true)
        .open(staged)?;
    let len = std::io::copy(input, &mut out)?;
    drop(out);
    let mut copied = File::open(staged)?;
    Ok(SyncFileDelta::Whole {
        len,
        sha256: hash_range(&mut copied, 0, len)?,
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[cfg(unix)]
    #[test]
    fn live_sync_append_and_replacement() {
        let dir = tempfile::tempdir().unwrap();
        let source = dir.path().join("log");
        fs::write(&source, b"first\n").unwrap();
        let first = prepare_file(
            "native/log".into(),
            &source,
            &dir.path().join("a"),
            SyncType::AppendLog,
            None,
        )
        .unwrap();
        let known = KnownFile {
            path: first.file.path,
            sync_type: SyncType::AppendLog,
            identity: first.file.identity,
            state: KnownFileState::Append {
                len: 6,
                prefix_sha256: lower_hex(Sha256::digest(b"first\n")),
            },
        };
        OpenOptions::new()
            .append(true)
            .open(&source)
            .unwrap()
            .write_all(b"next\n")
            .unwrap();
        let second = prepare_file(
            "native/log".into(),
            &source,
            &dir.path().join("b"),
            SyncType::AppendLog,
            Some(&known),
        )
        .unwrap();
        assert!(matches!(
            second.file.delta,
            SyncFileDelta::Append {
                from: 6,
                to: 11,
                ..
            }
        ));
        let replacement = dir.path().join("replacement");
        fs::write(&replacement, b"first\nnew\n").unwrap();
        fs::rename(replacement, &source).unwrap();
        let third = prepare_file(
            "native/log".into(),
            &source,
            &dir.path().join("c"),
            SyncType::AppendLog,
            Some(&known),
        )
        .unwrap();
        assert!(matches!(third.file.delta, SyncFileDelta::Whole { .. }));
        fs::write(&source, b"x").unwrap();
        let fourth = prepare_file(
            "native/log".into(),
            &source,
            &dir.path().join("d"),
            SyncType::AppendLog,
            Some(&known),
        )
        .unwrap();
        assert!(matches!(fourth.file.delta, SyncFileDelta::Whole { .. }));
    }
}
