//! Generic live-sync file deltas. The selector owns harness-specific policy.
use std::fs::{self, File, OpenOptions};
use std::io::{Read, Seek, SeekFrom, Write};
use std::path::{Path, PathBuf};

use anyhow::{Context, Result, ensure};
use mj_core::hex::lower_hex;
use mj_core::relay::{KnownFile, KnownFileState, SyncFile, SyncFileDelta, SyncType};
use sha2::{Digest, Sha256};

// Rewrite-detection window, not a limit. Replacement changes inode and
// truncation reduces size. An in-place rewrite earlier than this window at
// the same inode and size is missed; no observed harness does that (Prototype B).
pub const APPEND_REWRITE_WINDOW: u64 = 64 * 1024;

pub struct PreparedFile {
    pub file: SyncFile,
    /// The source of bytes for range reads; SQLite pages retain logical offsets.
    pub read_path: PathBuf,
}

/// Capture SQLite pages from one read transaction, including committed WAL pages.
pub fn prepare_sqlite_direct(
    path: String,
    source: &Path,
    staged: &Path,
    known: Option<&KnownFile>,
) -> Result<PreparedFile> {
    prepare_sqlite_direct_with_snapshot(path, source, staged, known, || {})
}

fn prepare_sqlite_direct_with_snapshot(
    path: String,
    source: &Path,
    staged: &Path,
    known: Option<&KnownFile>,
    snapshot: impl FnOnce(),
) -> Result<PreparedFile> {
    let db = rusqlite::Connection::open_with_flags(
        source,
        rusqlite::OpenFlags::SQLITE_OPEN_READ_ONLY | rusqlite::OpenFlags::SQLITE_OPEN_NO_MUTEX,
    )
    .with_context(|| format!("open SQLite database {}", source.display()))?;
    db.busy_timeout(std::time::Duration::from_secs(5))?;
    db.execute_batch("BEGIN")?;
    let page_size: u32 = db.query_row("PRAGMA page_size", [], |row| row.get(0))?;
    let page_count: u32 = db.query_row("PRAGMA page_count", [], |row| row.get(0))?;
    snapshot();
    let old = known
        .filter(|k| k.path == path && k.sync_type == SyncType::SqlitePages)
        .and_then(|k| match &k.state {
            KnownFileState::Pages {
                page_size: size,
                page_hashes,
            } if *size == page_size => Some(page_hashes),
            _ => None,
        });
    let mut output = File::create(staged)?;
    output.set_len(u64::from(page_size) * u64::from(page_count))?;
    let mut statement = db
        .prepare("SELECT pgno, data FROM sqlite_dbpage WHERE schema = 'main' ORDER BY pgno")
        .context("sqlite_dbpage unavailable: build bundled SQLite with SQLITE_ENABLE_DBPAGE_VTAB (include -DSQLITE_ENABLE_DBPAGE_VTAB in LIBSQLITE3_FLAGS)")?;
    let mut rows = statement.query([])?;
    let mut changed = Vec::new();
    let mut index = 0u32;
    while let Some(row) = rows.next()? {
        let pgno: u32 = row.get(0)?;
        let page = row.get_ref(1)?.as_blob()?;
        ensure!(
            pgno == index + 1 && page.len() == page_size as usize,
            "invalid SQLite page stream"
        );
        let hash = lower_hex(Sha256::digest(page));
        if old.and_then(|hashes| hashes.get(index as usize)) != Some(&hash) {
            output.seek(SeekFrom::Start(u64::from(index) * u64::from(page_size)))?;
            output.write_all(page)?;
            changed.push(index);
        }
        index += 1;
    }
    ensure!(index == page_count, "incomplete SQLite page stream");
    Ok(PreparedFile {
        file: SyncFile {
            path,
            sync_type: SyncType::SqlitePages,
            inode: None,
            delta: SyncFileDelta::Pages {
                page_size,
                page_count,
                changed,
            },
        },
        read_path: staged.to_path_buf(),
    })
}

fn hash_range(file: &mut (impl Read + Seek), offset: u64, len: u64) -> Result<String> {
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

fn append_delta(
    input: &mut (impl Read + Seek),
    from: u64,
    size: u64,
    tail_sha256: &str,
) -> Result<Option<SyncFileDelta>> {
    if from > size {
        return Ok(None);
    }
    let window = from.min(APPEND_REWRITE_WINDOW);
    if hash_range(input, from - window, window)? != tail_sha256 {
        return Ok(None);
    }
    if from == size {
        Ok(Some(SyncFileDelta::Unchanged))
    } else {
        Ok(Some(SyncFileDelta::Append {
            from,
            to: size,
            range_sha256: hash_range(input, from, size - from)?,
        }))
    }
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
            let delta = match known {
                Some(KnownFile {
                    inode: old_id,
                    state: KnownFileState::Append { len, tail_sha256 },
                    ..
                }) if id.is_some() && *old_id == id => {
                    append_delta(&mut input, *len, size, tail_sha256)?
                }
                _ => None,
            };
            if let Some(delta) = delta {
                read_path = source.to_path_buf();
                delta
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
            inode: id,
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

    #[test]
    fn live_sync_large_append_reads_only_tail_and_new_bytes() {
        struct Counted {
            inner: std::io::Cursor<Vec<u8>>,
            bytes: usize,
        }
        impl Read for Counted {
            fn read(&mut self, data: &mut [u8]) -> std::io::Result<usize> {
                let count = self.inner.read(data)?;
                self.bytes += count;
                Ok(count)
            }
        }
        impl Seek for Counted {
            fn seek(&mut self, pos: SeekFrom) -> std::io::Result<u64> {
                self.inner.seek(pos)
            }
        }
        let from = 8 * 1024 * 1024;
        let mut data = vec![b'a'; from];
        data.extend_from_slice(b"new bytes");
        let tail = lower_hex(Sha256::digest(
            &data[from - APPEND_REWRITE_WINDOW as usize..from],
        ));
        let mut input = Counted {
            inner: std::io::Cursor::new(data),
            bytes: 0,
        };
        let delta = append_delta(&mut input, from as u64, (from + 9) as u64, &tail).unwrap();
        assert!(matches!(delta, Some(SyncFileDelta::Append { .. })));
        assert_eq!(input.bytes, APPEND_REWRITE_WINDOW as usize + 9);
    }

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
            inode: first.file.inode,
            state: KnownFileState::Append {
                len: 6,
                tail_sha256: lower_hex(Sha256::digest(b"first\n")),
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

/// Discard a partial trailing record when recovering a JSONL log.
pub fn trim_append_log(path: &Path) -> Result<()> {
    let mut file = OpenOptions::new().read(true).write(true).open(path)?;
    let len = file.metadata()?.len();
    let mut end = len;
    let mut buf = [0u8; 65536];
    while end > 0 {
        let start = end.saturating_sub(buf.len() as u64);
        let size = (end - start) as usize;
        file.seek(SeekFrom::Start(start))?;
        file.read_exact(&mut buf[..size])?;
        if let Some(index) = buf[..size].iter().rposition(|b| *b == b'\n') {
            file.set_len(start + index as u64 + 1)?;
            return Ok(());
        }
        end = start;
    }
    file.set_len(0)?;
    Ok(())
}

/// Discard a partial final zstd frame; consume frames independently so a
/// decoder never reads ahead across a frame boundary.
pub fn trim_compressed_append_log(path: &Path) -> Result<()> {
    use std::io::BufReader;
    let file = OpenOptions::new().read(true).write(true).open(path)?;
    let size = file.metadata()?.len();
    let mut reader = BufReader::new(file);
    let mut complete = 0;
    while complete < size {
        let mut decoder = match zstd::stream::read::Decoder::with_buffer(reader) {
            Ok(decoder) => decoder.single_frame(),
            Err(_) => break,
        };
        let result = std::io::copy(&mut decoder, &mut std::io::sink());
        reader = decoder.finish();
        if result.is_err() {
            break;
        }
        let next = reader.stream_position()?;
        ensure!(next > complete, "compressed frame made no progress");
        complete = next;
    }
    // Reopen because decoder initialization consumes its reader on failure.
    OpenOptions::new()
        .write(true)
        .open(path)?
        .set_len(complete)?;
    Ok(())
}

/// Apply sparse changed pages to an existing base and adjust its page count.
pub fn apply_pages(
    base: &Path,
    delta: &Path,
    page_size: u32,
    page_count: u32,
    changed: &[u32],
) -> Result<()> {
    ensure!(
        (512..=65536).contains(&page_size) && page_size.is_power_of_two(),
        "invalid SQLite page size"
    );
    let mut input = File::open(delta)?;
    let mut output = OpenOptions::new()
        .read(true)
        .write(true)
        .create(true)
        .truncate(false)
        .open(base)?;
    let size = u64::from(page_size) * u64::from(page_count);
    ensure!(
        input.metadata()?.len() == size,
        "invalid SQLite delta length"
    );
    let mut page = vec![0; page_size as usize];
    let mut previous = None;
    for &index in changed {
        ensure!(
            index < page_count && previous.is_none_or(|p| index > p),
            "invalid SQLite page index"
        );
        let offset = u64::from(index) * u64::from(page_size);
        input.seek(SeekFrom::Start(offset))?;
        input.read_exact(&mut page)?;
        output.seek(SeekFrom::Start(offset))?;
        output.write_all(&page)?;
        previous = Some(index);
    }
    output.set_len(size)?;
    Ok(())
}

#[cfg(test)]
mod restore_tests {
    use super::*;

    #[test]
    fn live_sync_trims_partial_zstd_frame() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("log.zstd");
        let first = zstd::stream::encode_all(&b"first\n"[..], 0).unwrap();
        let second = zstd::stream::encode_all(&b"second\n"[..], 0).unwrap();
        let mut bytes = first.clone();
        bytes.extend_from_slice(&second[..second.len() - 2]);
        fs::write(&path, bytes).unwrap();
        trim_compressed_append_log(&path).unwrap();
        assert_eq!(fs::read(&path).unwrap(), first);
    }
}

/// Install a whole-file snapshot without exposing a partially written file.
pub fn replace_whole(source: &Path, destination: &Path) -> Result<()> {
    let parent = destination
        .parent()
        .context("whole-file destination has no parent")?;
    fs::create_dir_all(parent)?;
    let mut copy = tempfile::NamedTempFile::new_in(parent)?;
    std::io::copy(&mut File::open(source)?, &mut copy)?;
    copy.persist(destination).map_err(|error| error.error)?;
    Ok(())
}

#[cfg(test)]
mod sqlite_tests {
    use super::*;
    use mj_core::config::HarnessKind;

    #[test]
    fn live_sync_sqlite_direct_holds_snapshot_during_wal_commit() {
        let dir = tempfile::tempdir().unwrap();
        let db = dir.path().join("live.db");
        let connection = rusqlite::Connection::open(&db).unwrap();
        connection.execute_batch("PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; CREATE TABLE t (v TEXT); INSERT INTO t VALUES ('before');").unwrap();
        let base = dir.path().join("base");
        let first = prepare_sqlite_direct("db".into(), &db, &base, None).unwrap();
        let SyncFileDelta::Pages { page_size, .. } = first.file.delta else {
            panic!("expected pages")
        };
        let known = KnownFile {
            path: "db".into(),
            sync_type: SyncType::SqlitePages,
            inode: None,
            state: KnownFileState::Pages {
                page_size,
                page_hashes: fs::read(&base)
                    .unwrap()
                    .chunks_exact(page_size as usize)
                    .map(|p| lower_hex(Sha256::digest(p)))
                    .collect(),
            },
        };
        connection
            .execute("INSERT INTO t VALUES ('middle')", [])
            .unwrap();
        let expected = dir.path().join("expected");
        prepare_sqlite_direct("db".into(), &db, &expected, None).unwrap();
        let (go, receive) = std::sync::mpsc::channel();
        let (done, wait) = std::sync::mpsc::channel();
        let writer_db = db.clone();
        let writer = std::thread::spawn(move || {
            let writer = rusqlite::Connection::open(writer_db).unwrap();
            receive.recv().unwrap();
            writer
                .execute("INSERT INTO t VALUES ('after')", [])
                .unwrap();
            done.send(()).unwrap();
        });
        let actual = dir.path().join("actual");
        let prepared =
            prepare_sqlite_direct_with_snapshot("db".into(), &db, &actual, Some(&known), || {
                go.send(()).unwrap();
                wait.recv().unwrap();
            })
            .unwrap();
        writer.join().unwrap();
        let SyncFileDelta::Pages {
            page_size,
            page_count,
            changed,
        } = prepared.file.delta
        else {
            panic!("expected pages")
        };
        apply_pages(&base, &actual, page_size, page_count, &changed).unwrap();
        assert_eq!(fs::read(expected).unwrap(), fs::read(base).unwrap());
        assert_eq!(
            connection
                .query_row("SELECT count(*) FROM t", [], |row| row.get::<_, i64>(0))
                .unwrap(),
            3
        );
    }

    #[test]
    fn live_sync_sqlite_page_delta_reconstructs_a_live_wal_snapshot() {
        let dir = tempfile::tempdir().unwrap();
        let home = dir.path().join("home");
        let data = home.join(".data/opencode");
        fs::create_dir_all(&data).unwrap();
        let db = data.join("opencode.db");
        let live = rusqlite::Connection::open(&db).unwrap();
        live.execute_batch("PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; CREATE TABLE session (value TEXT); INSERT INTO session VALUES ('first');").unwrap();
        let first_dir = dir.path().join("first");
        fs::create_dir_all(&first_dir).unwrap();
        let first = crate::checkpoint::collect_native_sync_artifacts(
            HarnessKind::OpenCode,
            &home,
            "s",
            false,
            &first_dir,
        )
        .unwrap()
        .remove(0);
        let mj_core::archive::NativeArtifactData::File(base_source) = first.artifact.data else {
            panic!("expected staged DB")
        };
        let base = dir.path().join("base.db");
        fs::copy(&base_source, &base).unwrap();
        let bytes = fs::read(&base).unwrap();
        let raw = u16::from_be_bytes([bytes[16], bytes[17]]);
        let page_size = if raw == 1 { 65536 } else { u32::from(raw) };
        let hashes = bytes
            .chunks_exact(page_size as usize)
            .map(|page| lower_hex(Sha256::digest(page)))
            .collect();
        let known = KnownFile {
            path: "native/db".into(),
            sync_type: SyncType::SqlitePages,
            inode: None,
            state: KnownFileState::Pages {
                page_size,
                page_hashes: hashes,
            },
        };
        live.execute("INSERT INTO session VALUES ('second')", [])
            .unwrap();
        let (started_tx, started_rx) = std::sync::mpsc::channel();
        let (commit_tx, commit_rx) = std::sync::mpsc::channel();
        let writer_db = db.clone();
        let writer = std::thread::spawn(move || {
            let connection = rusqlite::Connection::open(writer_db).unwrap();
            connection
                .execute_batch("BEGIN IMMEDIATE; INSERT INTO session VALUES ('uncommitted');")
                .unwrap();
            started_tx.send(()).unwrap();
            commit_rx.recv().unwrap();
            connection.execute_batch("COMMIT;").unwrap();
        });
        started_rx.recv().unwrap();
        let second_dir = dir.path().join("second");
        fs::create_dir_all(&second_dir).unwrap();
        let second = crate::checkpoint::collect_native_sync_artifacts(
            HarnessKind::OpenCode,
            &home,
            "s",
            false,
            &second_dir,
        )
        .unwrap()
        .remove(0);
        commit_tx.send(()).unwrap();
        writer.join().unwrap();
        let mj_core::archive::NativeArtifactData::File(source) = second.artifact.data else {
            panic!("expected staged DB")
        };
        let delta = dir.path().join("delta");
        let prepared = prepare_file(
            "native/db".into(),
            &source,
            &delta,
            SyncType::SqlitePages,
            Some(&known),
        )
        .unwrap();
        let SyncFileDelta::Pages {
            page_size,
            page_count,
            changed,
        } = prepared.file.delta
        else {
            panic!("expected pages")
        };
        let expected = fs::read(&source).unwrap();
        let expected_count = expected
            .chunks_exact(page_size as usize)
            .enumerate()
            .filter(|(index, page)| {
                bytes.chunks_exact(page_size as usize).nth(*index) != Some(*page)
            })
            .count();
        assert_eq!(changed.len(), expected_count);
        apply_pages(&base, &delta, page_size, page_count, &changed).unwrap();
        assert_eq!(fs::read(&base).unwrap(), expected);
        let restored = rusqlite::Connection::open(&base).unwrap();
        let count: i64 = restored
            .query_row("SELECT count(*) FROM session", [], |row| row.get(0))
            .unwrap();
        assert_eq!(count, 2);
    }
}
