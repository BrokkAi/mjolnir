//! The worker's exit record, written so that a full disk cannot silence it.
//!
//! A worker stops when it can no longer write its journal, and on a full disk
//! that is exactly when creating a new file fails too. So once the worker has
//! recovered its durable state it reserves the record: `worker-exit.json`
//! holding `null` padded with spaces, which every reader takes as "no exit
//! record". At exit the reason is written over those bytes in place, which
//! needs no new blocks on ext4, XFS and similar filesystems. Before the
//! reservation exists (a worker that fails during startup) the record is
//! created the ordinary way.

use std::io::{Seek, Write};
use std::path::Path;

use anyhow::{Context, Result};

/// Room for a reason with a bridge's stderr tail after it.
pub const RESERVED_EXIT_RECORD_BYTES: usize = 16 * 1024;

/// Reserve the record's space while the disk still has some.
pub fn reserve(root: &Path) -> Result<()> {
    let mut body = b"null".to_vec();
    body.resize(RESERVED_EXIT_RECORD_BYTES, b' ');
    body[RESERVED_EXIT_RECORD_BYTES - 1] = b'\n';
    let path = root.join(mj_core::relay::WORKER_EXIT_FILE);
    mj_core::config::atomic_write(&path, &body)
        .with_context(|| format!("reserve the worker exit record {}", path.display()))
}

/// Write the exit record: over a reservation in place, or as a new file.
pub fn write(root: &Path, reason: &str, refusal: Option<&str>) -> Result<()> {
    write_with_recent_log(root, reason, refusal, None, &[])
}

/// Include the newest diagnostics, fitting escaped JSON into the existing blocks.
pub fn write_with_recent_log(
    root: &Path,
    reason: &str,
    refusal: Option<&str>,
    startup_failure: Option<&mj_core::relay::WorkerHarnessStartupFailure>,
    recent_log: &[String],
) -> Result<()> {
    let path = root.join(mj_core::relay::WORKER_EXIT_FILE);
    let reserved = std::fs::metadata(&path)
        .ok()
        .filter(|metadata| metadata.is_file())
        .map(|metadata| metadata.len() as usize)
        .filter(|length| *length > 0);
    let at = chrono::Utc::now().to_rfc3339_opts(chrono::SecondsFormat::Secs, true);
    let budget = reserved.unwrap_or(RESERVED_EXIT_RECORD_BYTES);
    let mut reason = reason.to_owned();
    let mut refusal = refusal.map(str::to_owned);
    let mut recent_log = recent_log.to_vec();
    let mut startup_failure = startup_failure.cloned();
    // Keep reason/refusal first, but reserve most of the record for the tail.
    // JSON escaping can make a bounded in-memory line six times larger on disk.
    let shorten = |text: &mut String, limit: usize| {
        if text.len() > limit {
            text.truncate(text.floor_char_boundary(limit.saturating_sub(3)));
            text.push('…');
        }
    };
    // Even control characters in the marker must fit the reservation.
    if let Some(failure) = &mut startup_failure {
        shorten(&mut failure.message, budget / 8);
    }
    if !recent_log.is_empty() {
        shorten(&mut reason, budget / 8);
        if let Some(refusal) = &mut refusal {
            shorten(refusal, budget / 8);
        }
    }
    let body = |reason: &str, refusal: &Option<String>, recent_log: &[String]| -> Result<Vec<u8>> {
        let mut record = serde_json::json!({
            "reason": reason,
            "refusal": refusal,
            "at": at,
            "version": env!("CARGO_PKG_VERSION"),
            "recent_log": recent_log,
        });
        if let Some(failure) = &startup_failure {
            record["harness_startup_failure"] = serde_json::to_value(failure)?;
        }
        Ok(serde_json::to_vec(&record)?)
    };
    let mut bytes = body(&reason, &refusal, &recent_log)?;
    while bytes.len() > budget {
        if let Some(first) = recent_log.first_mut() {
            let excess = bytes.len() - budget;
            // Trim by encoded JSON bytes, preserving the newest text even
            // when control characters expand to six bytes each.
            let mut encoded = 0;
            let remove = first
                .char_indices()
                .find_map(|(index, character)| {
                    encoded += match character {
                        '"' | '\\' | '\u{08}' | '\u{0c}' | '\n' | '\r' | '\t' => 2,
                        character if character <= '\u{1f}' => 6,
                        character => character.len_utf8(),
                    };
                    (encoded >= excess).then_some(index + character.len_utf8())
                })
                .unwrap_or(first.len());
            first.drain(..remove);
            if first.is_empty() {
                recent_log.remove(0);
            }
        } else if reason.len() > 3 {
            let limit = reason.len().saturating_sub((bytes.len() - budget).max(4));
            shorten(&mut reason, limit);
        } else if let Some(text) = &mut refusal {
            if text.len() > 3 {
                let limit = text.len().saturating_sub((bytes.len() - budget).max(4));
                shorten(text, limit);
            } else {
                refusal = None;
            }
        } else {
            anyhow::bail!("worker exit record reservation is too small ({budget} bytes)");
        }
        bytes = body(&reason, &refusal, &recent_log)?;
    }
    let Some(reserved) = reserved else {
        return mj_core::config::atomic_write(&path, &bytes)
            .with_context(|| format!("write the worker exit record {}", path.display()));
    };
    bytes.resize(reserved, b' ');
    let mut file = std::fs::OpenOptions::new()
        .write(true)
        .open(&path)
        .with_context(|| format!("open the reserved worker exit record {}", path.display()))?;
    file.rewind()?;
    file.write_all(&bytes)
        .and_then(|()| file.sync_data())
        .with_context(|| format!("write the reserved worker exit record {}", path.display()))
}

/// Record why the worker is exiting with `error`. The worker's own clients
/// watch for their connection to close and then read this record, so it has
/// to be on disk before the first of them is disconnected.
///
/// The failure is logged first so the record's recent log carries it.
pub fn record_worker_error(root: &Path, error: &anyhow::Error) {
    tracing::error!(
        error = format!("{error:#}"),
        "Mjolnir worker exited with an error"
    );
    if !root.is_dir() {
        return;
    }
    let refusal = mj_core::refusal::Refusal::of(error);
    let startup_failure = error.downcast_ref::<mj_core::relay::WorkerHarnessStartupFailure>();
    if let Err(write_error) = write_with_recent_log(
        root,
        &crate::acp::worker_exit_reason(error),
        refusal.as_ref().map(mj_core::refusal::Refusal::message),
        startup_failure,
        &mj_core::logging::stderr_writer().recent_log(),
    ) {
        mj_core::diagnostic_stderr!("Mjolnir: could not write worker exit record: {write_error:#}");
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[derive(serde::Deserialize)]
    struct Record {
        reason: String,
    }

    // Hard-won: 540c920: A full target disk left workers unreachable without persisting the reason into their reserved exit record.
    #[test]
    fn a_reservation_reads_as_no_record_and_takes_the_reason_in_place() {
        let root = tempfile::tempdir().unwrap();
        reserve(root.path()).unwrap();
        let path = root.path().join(mj_core::relay::WORKER_EXIT_FILE);
        let reserved: Option<Record> =
            serde_json::from_slice(&std::fs::read(&path).unwrap()).unwrap();
        assert!(
            reserved.is_none(),
            "a reservation must read as no exit record"
        );

        #[cfg(unix)]
        let inode = {
            use std::os::unix::fs::MetadataExt;
            std::fs::metadata(&path).unwrap().ino()
        };
        let failure = mj_core::relay::WorkerHarnessStartupFailure {
            kind: None,
            message: "could not open the native ACP session".into(),
        };
        write_with_recent_log(
            root.path(),
            "relay coordinator failed: No space left on device (os error 28)",
            None,
            Some(&failure),
            &[],
        )
        .unwrap();
        let bytes = std::fs::read(&path).unwrap();
        let marked: serde_json::Value = serde_json::from_slice(&bytes).unwrap();
        assert_eq!(
            marked["harness_startup_failure"]["message"],
            failure.message
        );
        assert_eq!(bytes.len(), RESERVED_EXIT_RECORD_BYTES);
        let record: Option<Record> = serde_json::from_slice(&bytes).unwrap();
        assert!(record.unwrap().reason.contains("No space left on device"));
        #[cfg(unix)]
        {
            use std::os::unix::fs::MetadataExt;
            assert_eq!(
                std::fs::metadata(&path).unwrap().ino(),
                inode,
                "the record must be written in place, not as a new file"
            );
        }
        reserve(root.path()).unwrap();
        let next_boot: Option<Record> =
            serde_json::from_slice(&std::fs::read(&path).unwrap()).unwrap();
        assert!(next_boot.is_none(), "the next boot must clear the marker");
    }

    #[test]
    fn a_long_reason_is_shortened_to_fit_the_reservation() {
        let root = tempfile::tempdir().unwrap();
        reserve(root.path()).unwrap();
        let reason = format!("journal write failed: {}", "é".repeat(20_000));
        let tail = vec![format!("{}newest diagnostic\n", "\0\"é".repeat(5000))];
        write_with_recent_log(root.path(), &reason, None, None, &tail).unwrap();
        let bytes = std::fs::read(root.path().join(mj_core::relay::WORKER_EXIT_FILE)).unwrap();
        assert_eq!(bytes.len(), RESERVED_EXIT_RECORD_BYTES);
        let record: Option<Record> = serde_json::from_slice(&bytes).unwrap();
        let record = record.unwrap();
        assert!(record.reason.starts_with("journal write failed: "));
        assert!(record.reason.ends_with('…'));
        let value: serde_json::Value = serde_json::from_slice(&bytes).unwrap();
        assert!(
            value["recent_log"][0]
                .as_str()
                .unwrap()
                .ends_with("newest diagnostic\n")
        );
    }
}
