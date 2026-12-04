//! Read-only inspection of stopped and live worker roots.
#![cfg(unix)]

mj_core::enable_test_fixtures_on_startup!();
use mj_core::relay::{RELAY_STATE_FILE, RelaySnapshot};
use std::fs;
use std::process::Command;

fn inspect(root: &std::path::Path, mode: &str) -> std::process::Output {
    Command::new(env!("CARGO_BIN_EXE_mj-worker"))
        .args([
            "worker",
            "inspect-root",
            "--mode",
            mode,
            "--command-id",
            "missing",
            "--root",
        ])
        .arg(root)
        .output()
        .unwrap()
}

#[test]
fn inspect_root_preserves_old_snapshot_refuses_live_lock_and_fence() {
    let dir = tempfile::tempdir().unwrap();
    let missing = dir.path().join("missing");
    let out = inspect(&missing, "summary");
    assert!(out.status.success());
    assert_eq!(
        serde_json::from_slice::<serde_json::Value>(&out.stdout).unwrap()["present"],
        false
    );
    assert!(!missing.exists());
    let lock = fs::File::create(dir.path().join("worker.lock")).unwrap();
    let mut snapshot = RelaySnapshot::new("test".into());
    snapshot.format_version = 35;
    let bytes = serde_json::to_vec(&snapshot).unwrap();
    fs::write(dir.path().join(RELAY_STATE_FILE), &bytes).unwrap();
    for mode in ["receipt-check", "summary", "export-events"] {
        let out = inspect(dir.path(), mode);
        assert!(
            out.status.success(),
            "{}",
            String::from_utf8_lossy(&out.stdout)
        );
        let value: serde_json::Value = serde_json::from_slice(&out.stdout).unwrap();
        assert_eq!(value["present"], true);
        if mode == "receipt-check" {
            assert_eq!(value["handled_commands"]["missing"], false);
        }
        if mode == "export-events" {
            assert_eq!(value["events"], serde_json::json!([]));
        }
        assert_eq!(fs::read(dir.path().join(RELAY_STATE_FILE)).unwrap(), bytes);
    }
    lock.try_lock().unwrap();
    let out = inspect(dir.path(), "summary");
    assert_eq!(out.status.code(), Some(42));
    assert_eq!(
        serde_json::from_slice::<serde_json::Value>(&out.stdout).unwrap()["error"],
        "root_in_use_by_live_worker"
    );
    lock.unlock().unwrap();
    fs::write(
        dir.path().join(RELAY_STATE_FILE),
        br#"{"format_version":1036}"#,
    )
    .unwrap();
    let out = inspect(dir.path(), "summary");
    assert!(!out.status.success());
    let value: serde_json::Value = serde_json::from_slice(&out.stdout).unwrap();
    assert_eq!(value["error"], "unsupported_schema_version");
    assert_eq!(value["format_version"], 1036);
}

#[test]
fn inspect_export_reads_sealed_and_active_events_in_order_with_receipts() {
    use mj_core::relay::{
        RELAY_JOURNAL_DIR, RELAY_PROTOCOL_VERSION, RelayCommand, RelayObservation, RelayRequest,
        RelayRequestEnvelope, RelayResponseBody,
    };
    use mj_worker::relay::DurableRelay;

    let root = tempfile::tempdir().unwrap();
    fs::File::create(root.path().join("worker.lock")).unwrap();
    let mut relay = DurableRelay::open(root.path(), "inspect-test", "test").unwrap();
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "original".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    let response = relay.handle(RelayRequestEnvelope {
        request_id: "request".into(),
        protocol_version: RELAY_PROTOCOL_VERSION,
        request: RelayRequest::Submit {
            command_id: "receipt-1".into(),
            command: RelayCommand::Prompt {
                prompt: vec![agent_client_protocol::v1::schema::ContentBlock::from(
                    "fixture",
                )],
            },
        },
    });
    assert!(
        matches!(response.body, RelayResponseBody::Ok { .. }),
        "{:?}",
        response.body
    );
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "next".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    drop(relay);
    // Reconstruct a legacy root to exercise inspection of both sealed and
    // active JSONL segments, using the relay's authoritative state and events.
    let snapshot = mj_worker::stand_in_relay::read_relay_snapshot(root.path()).unwrap();
    let events = mj_worker::stand_in_relay::read_relay_events(root.path()).unwrap();
    fs::remove_file(root.path().join("relay.db")).unwrap();
    fs::write(
        root.path().join(RELAY_STATE_FILE),
        serde_json::to_vec(&snapshot).unwrap(),
    )
    .unwrap();
    let journal = root.path().join(RELAY_JOURNAL_DIR);
    fs::create_dir_all(&journal).unwrap();
    let active = journal.join("active.jsonl");
    let mut bytes = Vec::new();
    for event in events {
        serde_json::to_writer(&mut bytes, &event).unwrap();
        bytes.push(b'\n');
    }
    let expected: Vec<serde_json::Value> = bytes
        .split(|b| *b == b'\n')
        .filter(|line| !line.is_empty())
        .map(|line| serde_json::from_slice(line).unwrap())
        .collect();
    let split = bytes.iter().position(|b| *b == b'\n').unwrap() + 1;
    let first = root.path().join("first-event");
    fs::write(&first, &bytes[..split]).unwrap();
    let compressed = Command::new("gzip").arg("-c").arg(&first).output().unwrap();
    assert!(compressed.status.success());
    fs::write(
        journal.join("segment-00000000000000000001-00000000000000000001.jsonl.gz"),
        compressed.stdout,
    )
    .unwrap();
    fs::write(&active, &bytes[split..]).unwrap();
    let out = inspect(root.path(), "export-events");
    assert!(
        out.status.success(),
        "{}",
        String::from_utf8_lossy(&out.stdout)
    );
    let value: serde_json::Value = serde_json::from_slice(&out.stdout).unwrap();
    let events = value["events"].as_array().unwrap();
    assert!(events.len() >= 3);
    assert_eq!(events, &expected);
    let ordinals: Vec<_> = events
        .iter()
        .map(|event| event["ordinal"].as_u64().unwrap())
        .collect();
    assert!(ordinals.windows(2).all(|pair| pair[1] == pair[0] + 1));
    assert!(value["handled_commands"]["receipt-1"]["accepted_ordinal"].is_u64());
    assert!(
        value["handled_commands"]["receipt-1"]
            .get("outcome")
            .is_some()
    );
    assert!(
        events
            .iter()
            .any(|event| event["command_id"] == "receipt-1")
    );
}
