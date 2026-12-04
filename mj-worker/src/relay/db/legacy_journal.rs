//! Strict read-only access to journals written by legacy relay versions.
use super::super::RELAY_EVENT_BYTE_BUDGET;
use anyhow::{Context, Result, bail};
use flate2::read::GzDecoder;
use mj_core::relay::{RelayEvent, protocol::read_bounded_line};
use std::{fs::File, ops::ControlFlow, path::Path};

#[derive(Debug, Clone)]
pub(in crate::relay) struct RelayJournalSpan {
    pub(crate) file_first_ordinal: u64,
    pub(crate) file_last_ordinal: u64,
}

pub(in crate::relay) fn sealed_relay_journal_metadata(path: &Path) -> Result<RelayJournalSpan> {
    let Some(name) = path.file_name().and_then(|name| name.to_str()) else {
        bail!("relay segment has a non-UTF-8 name: {}", path.display());
    };
    let Some(range) = name
        .strip_prefix("segment-")
        .and_then(|name| name.strip_suffix(".jsonl.gz"))
    else {
        bail!("invalid sealed relay segment name {}", path.display());
    };
    let Some((first, last)) = range.split_once('-') else {
        bail!("invalid sealed relay segment range {}", path.display());
    };
    let first = first
        .parse::<u64>()
        .with_context(|| format!("parse first ordinal from {}", path.display()))?;
    let last = last
        .parse::<u64>()
        .with_context(|| format!("parse last ordinal from {}", path.display()))?;
    if first == 0 || first > last {
        bail!("invalid sealed relay segment range {first}-{last}");
    }
    Ok(RelayJournalSpan {
        file_first_ordinal: first,
        file_last_ordinal: last,
    })
}

pub(in crate::relay) fn visit_relay_journal_file(
    path: &Path,
    mut visitor: impl FnMut(RelayEvent, usize) -> Result<ControlFlow<()>>,
) -> Result<()> {
    if !path.exists() {
        return Ok(());
    }
    let file = File::open(path).with_context(|| format!("open {}", path.display()))?;
    let reader: Box<dyn std::io::Read> = if path.extension().is_some_and(|ext| ext == "gz") {
        Box::new(GzDecoder::new(file))
    } else {
        Box::new(file)
    };
    let mut reader = std::io::BufReader::new(reader);
    let mut line = Vec::new();
    let mut offset = 0_u64;
    loop {
        let (consumed, terminated) =
            read_bounded_line(&mut reader, &mut line, RELAY_EVENT_BYTE_BUDGET)
                .with_context(|| format!("read relay journal {}", path.display()))?;
        if consumed == 0 || !terminated {
            return Ok(());
        }
        let record_offset = offset;
        offset = offset
            .checked_add(u64::try_from(consumed).context("relay journal length overflow")?)
            .context("relay journal length overflow")?;
        if line.is_empty() {
            continue;
        }
        let event = serde_json::from_slice(&line).with_context(|| {
            format!(
                "parse relay journal {} at byte offset {record_offset}",
                path.display()
            )
        })?;
        if visitor(event, line.len())?.is_break() {
            return Ok(());
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::relay::RELAY_ACTIVE_SEGMENT;
    use mj_core::clock::epoch_millis;
    use mj_core::relay::{
        RELAY_EVENT_FORMAT_V1, RELAY_EVENT_GENESIS_DIGEST, RelayObservation, relay_event_digest,
    };
    use std::io::Write;
    // Hard-won: 97bd9199: a torn writer append previously aborted read-only attach replay.
    #[test]
    fn a_read_only_replay_tolerates_a_torn_active_tail_and_serves_the_newest_record() {
        // An attach serving the hot segment can read it while the worker is
        // mid-append, catching a final record with no trailing newline. That
        // partial write must not fail the replay: every complete record —
        // including the most recent — has to be delivered, and the live file
        // must be left untouched for the writer to finish.
        let temp = tempfile::tempdir().unwrap();
        let path = temp.path().join(RELAY_ACTIVE_SEGMENT);
        let mut file = File::create(&path).unwrap();
        let mut previous_digest = RELAY_EVENT_GENESIS_DIGEST.to_owned();
        for ordinal in 1..=3 {
            let event = RelayEvent {
                format: RELAY_EVENT_FORMAT_V1,
                ordinal,
                previous_digest: previous_digest.clone(),
                digest: String::new(),
                recorded_at_ms: epoch_millis(),
                command_id: None,
                observation: RelayObservation::Warning {
                    message: format!("event {ordinal}"),
                },
            };
            let event = RelayEvent {
                digest: relay_event_digest(&event).unwrap(),
                ..event
            };
            previous_digest = event.digest.clone();
            serde_json::to_writer(&mut file, &event).unwrap();
            file.write_all(b"\n").unwrap();
        }
        // A torn, in-flight fourth record: content began but the closing bytes
        // and newline are not on disk yet.
        file.write_all(br#"{"ordinal":4,"previous_digest":"#)
            .unwrap();
        file.sync_all().unwrap();
        let len_before = path.metadata().unwrap().len();

        let mut seen = Vec::new();
        visit_relay_journal_file(&path, |event, _| {
            seen.push(event.ordinal);
            Ok(ControlFlow::Continue(()))
        })
        .expect("a read-only replay must tolerate a torn tail");

        assert_eq!(
            seen,
            vec![1, 2, 3],
            "every complete record, including the most recent, must be served"
        );
        assert_eq!(
            path.metadata().unwrap().len(),
            len_before,
            "a read-only replay must not truncate the live segment"
        );
    }
}
