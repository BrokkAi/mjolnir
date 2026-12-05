use super::*;
use base64::Engine as _;
use mj_core::hex::lower_hex;

use std::io::{Read, Write};
use std::process::Command;
use std::sync::Mutex;

use crate::archive::{
    CanonicalExecutionState, CanonicalQueuedCommandKind, CanonicalQueuedPrompt,
    CanonicalSessionState, CanonicalTranscriptItem, GitOutput,
};

const SESSION: &str = "018f9dd2-a3b4-7c8d-9000-123456789abc";
const NATIVE: &str = "0190aabb-ccdd-7eef-9000-abcdef012345";

/// Runs real Git, but counts repair fetches and can make them fail without
/// reaching a network remote.
struct RecordingGit {
    fetch_failure: bool,
    fetches: Mutex<usize>,
}

impl RecordingGit {
    fn forwarding() -> Self {
        Self {
            fetch_failure: false,
            fetches: Mutex::new(0),
        }
    }

    fn with_fetch_failure() -> Self {
        Self {
            fetch_failure: true,
            fetches: Mutex::new(0),
        }
    }

    fn fetches(&self) -> usize {
        *self.fetches.lock().unwrap()
    }
}

impl GitCommandRunner for RecordingGit {
    fn run(&self, repository: &Path, command: &GitCommand) -> Result<GitOutput> {
        if command
            .arguments
            .first()
            .is_some_and(|first| first == "fetch")
        {
            *self.fetches.lock().unwrap() += 1;
            if self.fetch_failure {
                return Ok(GitOutput {
                    status: 128,
                    stdout: Vec::new(),
                    stderr: b"fatal: could not read from remote repository".to_vec(),
                });
            }
        }
        SystemGit.run(repository, command)
    }
}

// Hard-won: f7bf63fc: a new session with no accepted prompt could not be checkpointed because export required native history.
#[test]
fn empty_native_artifacts_allowed_only_for_unprompted_sessions() {
    let temp = tempfile::tempdir().unwrap();
    let error = collect_native_artifacts(HarnessKind::Codex, temp.path(), NATIVE, false)
        .unwrap_err()
        .to_string();
    assert_eq!(error, "no session artifacts found");
    let artifacts =
        collect_native_artifacts(HarnessKind::Codex, temp.path(), NATIVE, true).unwrap();
    assert!(artifacts.is_empty());
}

/// dsh-acp writes an ACP projection at `sessions/<id>.json`, while native DSH
/// writes `dsh-home/sessions/<project-key>/<id>/session.v4.jsonl.zstd`. Both
/// refuse a different workspace path. A checkpoint keeps both records, and a
/// restore rewrites the projection and native log for its new workspace.
#[test]
fn dsh_checkpoint_relocates_the_projection_and_native_log() {
    const DSH_NATIVE: &str = "dsh-a17182fbf3f34a218842f9d5abb0702f";
    assert_eq!(
        restore::dsh_project_key(Path::new("/tmp/a b😀")).unwrap(),
        "--tmp-a~0020b~D83D~DE00--"
    );
    // A record as dsh-acp 0.2.0 wrote it, with its system prompt shortened.
    let record = serde_json::json!({
        "id": DSH_NATIVE,
        "cwd": "/old/workspace/project",
        "additional_directories": ["/old/workspace/library"],
        "title": "hi",
        "created_at": "2026-10-22T15:28:27.177270667Z",
        "updated_at": "2026-10-22T15:28:27.177860889Z",
        "config": {"model": "deepseek-flash", "mode": "agent", "permission_mode": "ask", "network": true},
        "system_prompt": null,
        "messages": [
            {"role": "system", "content": "You are DeepSeek Harness"},
            {"role": "user", "content": "hi"}
        ],
        "prompt_blocks": {"1": [{"type": "text", "text": "hi"}]},
        "message_ids": {"1": "history-message-1"},
        "pending_steering": [],
        "tool_outcomes": {},
        "compactions": [],
        "usage": {"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0,
                  "prompt_cache_hit_tokens": 0, "prompt_cache_miss_tokens": 0},
        "context_used": 0,
        "parent_session_id": null
    });
    let temp = tempfile::tempdir().unwrap();
    let sessions = temp.path().join("sessions");
    fs::create_dir_all(&sessions).unwrap();
    fs::write(
        sessions.join(format!("{DSH_NATIVE}.json")),
        serde_json::to_vec_pretty(&record).unwrap(),
    )
    .unwrap();
    fs::write(sessions.join(format!(".{DSH_NATIVE}.0f3c.tmp")), b"{\"id\"").unwrap();
    fs::write(sessions.join("dsh-another.json"), b"{}").unwrap();
    fs::write(temp.path().join("AGENTS.md"), b"instructions").unwrap();
    let native_header = serde_json::json!({
        "type": "session",
        "version": 4,
        "id": DSH_NATIVE,
        "createdAt": 1,
        "cwd": "/old/workspace/project",
        "isSeeded": false,
        "delegationDepth": 0
    });
    let native_events = b"{\"type\":\"session/end-seed\",\"seq\":0,\"time\":1,\"data\":{}}\n";
    let native_relative = Path::new("dsh-home")
        .join("sessions")
        .join(restore::dsh_project_key(Path::new("/old/workspace/project")).unwrap())
        .join(DSH_NATIVE)
        .join("session.v4.jsonl.zstd");
    fs::create_dir_all(temp.path().join(native_relative.parent().unwrap())).unwrap();
    let mut header_line = serde_json::to_vec(&native_header).unwrap();
    header_line.push(b'\n');
    let mut native_log = zstd::stream::encode_all(header_line.as_slice(), 0).unwrap();
    native_log.extend(zstd::stream::encode_all(native_events.as_slice(), 0).unwrap());
    fs::write(temp.path().join(&native_relative), &native_log).unwrap();
    let other_native = Path::new("dsh-home")
        .join("sessions")
        .join(restore::dsh_project_key(Path::new("/old/workspace/project")).unwrap())
        .join("dsh-another")
        .join("session.v4.jsonl.zstd");
    fs::create_dir_all(temp.path().join(other_native.parent().unwrap())).unwrap();
    fs::write(temp.path().join(other_native), b"another session").unwrap();

    let artifacts =
        collect_native_artifacts(HarnessKind::Dsh, temp.path(), DSH_NATIVE, false).unwrap();
    let projection = Path::new("sessions").join(format!("{DSH_NATIVE}.json"));
    let mut expected_paths = [projection.clone(), native_relative.clone()];
    expected_paths.sort();
    assert_eq!(
        artifacts
            .iter()
            .map(|artifact| artifact.relative_path.as_path())
            .collect::<Vec<_>>(),
        expected_paths
            .iter()
            .map(PathBuf::as_path)
            .collect::<Vec<_>>()
    );

    let moved = temp.path().join("moved workspace");
    assert_eq!(
        restored_native_relative_path(HarnessKind::Dsh, &projection, Some(&moved)).unwrap(),
        projection
    );
    let projection_artifact = artifacts
        .iter()
        .find(|artifact| artifact.relative_path == projection)
        .unwrap();
    let restored: serde_json::Value = serde_json::from_slice(
        &restored_native_artifact_bytes(
            HarnessKind::Dsh,
            DSH_NATIVE,
            &projection,
            &artifact_bytes(projection_artifact),
            Some(&moved),
            temp.path(),
        )
        .unwrap(),
    )
    .unwrap();
    let mut expected = record;
    expected["cwd"] = moved.to_str().unwrap().into();
    assert_eq!(restored, expected);

    let moved_native = Path::new("dsh-home")
        .join("sessions")
        .join(restore::dsh_project_key(&moved).unwrap())
        .join(DSH_NATIVE)
        .join("session.v4.jsonl.zstd");
    assert_eq!(
        restored_native_relative_path(HarnessKind::Dsh, &native_relative, Some(&moved)).unwrap(),
        moved_native
    );
    let native_artifact = artifacts
        .iter()
        .find(|artifact| artifact.relative_path == native_relative)
        .unwrap();
    let restored_native = restored_native_artifact_bytes(
        HarnessKind::Dsh,
        DSH_NATIVE,
        &native_relative,
        &artifact_bytes(native_artifact),
        Some(&moved),
        temp.path(),
    )
    .unwrap();
    let unpacked = zstd::stream::decode_all(restored_native.as_slice()).unwrap();
    let newline = unpacked.iter().position(|byte| *byte == b'\n').unwrap();
    let (header, events) = (&unpacked[..newline], &unpacked[newline + 1..]);
    let header: serde_json::Value = serde_json::from_slice(header).unwrap();
    assert_eq!(header["cwd"], moved.to_str().unwrap());
    assert_eq!(events, native_events);
}

/// OpenCode 2 keeps its logins in the same database as its sessions. A
/// checkpoint taken while OpenCode runs carries the sessions, including the
/// pages still only in the write-ahead log, and no byte of any login. Resuming
/// it into a home that kept its files, log included, restores those sessions
/// without replaying the old log over them.
#[test]
fn an_opencode_checkpoint_keeps_live_sessions_and_no_login_secret() {
    let temp = tempfile::tempdir().unwrap();
    let (mut spec, _) = fixture(temp.path());
    spec.session.harness_kind = HarnessKind::OpenCode;
    spec.harness_home = temp.path().join("opencode");
    let data = spec.harness_home.join(".data/opencode");
    fs::create_dir_all(&data).unwrap();
    let secrets = [
        "sk-checkpoint-api-key",
        "access-checkpoint-token",
        "refresh-checkpoint-token",
        "sk-checkpoint-newer-key",
    ];
    // OpenCode's open connection keeps the newest pages in its log.
    let live = rusqlite::Connection::open(data.join("opencode.db")).unwrap();
    live.execute_batch(
        "PRAGMA journal_mode = WAL;
         PRAGMA wal_autocheckpoint = 0;
         CREATE TABLE credential (id text PRIMARY KEY, integration_id text, label text NOT NULL,
             value text NOT NULL, connector_id text, method_id text, active integer,
             time_created integer NOT NULL, time_updated integer NOT NULL);
         CREATE TABLE account (id text PRIMARY KEY, email text, url text, access_token text,
             refresh_token text, token_expiry integer, time_created integer, time_updated integer);
         CREATE TABLE control_account (email text, url text, access_token text, refresh_token text,
             token_expiry integer, active integer, time_created integer, time_updated integer);
         CREATE TABLE session_v2 (id text PRIMARY KEY, title text, directory text);",
    )
    .unwrap();
    let credential = |id: &str, key: &str| {
        live.execute(
            "INSERT INTO credential VALUES (?1, 'deepseek', 'DeepSeek', ?2, NULL, NULL, 1, 1, 1)",
            [id.to_owned(), format!(r#"{{"type":"key","key":"{key}"}}"#)],
        )
        .unwrap();
    };
    credential("cred", secrets[0]);
    live.execute(
        "INSERT INTO account VALUES ('acct', 'me@example.com', 'https://opencode.ai', ?1, ?2, 0, 1, 1)",
        [secrets[1], secrets[2]],
    )
    .unwrap();
    live.execute(
        "INSERT INTO control_account VALUES ('me@example.com', 'https://opencode.ai', ?1, ?2, 0, 1, 1, 1)",
        [secrets[1], secrets[2]],
    )
    .unwrap();
    live.execute(
        "INSERT INTO session_v2 VALUES ('ses_old', 'in the file', '/work/app')",
        [],
    )
    .unwrap();
    // These logins reach the database file itself; the newest login and
    // session are only in the log.
    live.execute_batch("PRAGMA wal_checkpoint(TRUNCATE);")
        .unwrap();
    credential("cred_newer", secrets[3]);
    live.execute(
        "INSERT INTO session_v2 VALUES ('ses_live', 'still in the log', '/work/app')",
        [],
    )
    .unwrap();
    assert!(data.join("opencode.db-wal").metadata().unwrap().len() > 0);
    // The home a resume finds: the files as they stood while OpenCode ran.
    let retained = temp.path().join("retained");
    fs::create_dir_all(retained.join(".data/opencode")).unwrap();
    for file in ["opencode.db", "opencode.db-wal", "opencode.db-shm"] {
        fs::copy(data.join(file), retained.join(".data/opencode").join(file)).unwrap();
    }

    export_checkpoint(&spec).unwrap();
    drop(live);

    let archive = read_archive_verified(&spec.output_path).unwrap();
    let native = archive
        .manifest
        .payloads
        .iter()
        .filter_map(|descriptor| match &descriptor.role {
            PayloadRole::NativeArtifact { relative_path } => Some(relative_path.clone()),
            _ => None,
        })
        .collect::<Vec<_>>();
    assert_eq!(native, [PathBuf::from(".data/opencode/opencode.db")]);
    for descriptor in &archive.manifest.payloads {
        let payload = archive.payload(descriptor).unwrap();
        for secret in secrets {
            assert!(
                !payload
                    .windows(secret.len())
                    .any(|window| window == secret.as_bytes()),
                "the checkpoint carries {secret} in {:?}",
                descriptor.role
            );
        }
    }

    restore_checkpoint(
        &CheckpointRestoreSpec {
            report_root: None,
            archive_path: spec.output_path.clone(),
            workspace_root: spec.workspace_root.clone(),
            relay_root: temp.path().join("restored-relay"),
            harness_home: retained.clone(),
            restore_repositories: false,
            restore_native: true,
            queue_policy: QueueRestorePolicy::Restore,
            primary_repository_root: None,
        },
        &SystemGit,
    )
    .unwrap();

    let restored = rusqlite::Connection::open(retained.join(".data/opencode/opencode.db")).unwrap();
    let mut sessions = restored
        .prepare("SELECT id FROM session_v2 ORDER BY id")
        .unwrap();
    let sessions = sessions
        .query_map([], |row| row.get::<_, String>(0))
        .unwrap()
        .collect::<rusqlite::Result<Vec<_>>>()
        .unwrap();
    assert_eq!(sessions, ["ses_live", "ses_old"]);
    for table in ["credential", "account", "control_account"] {
        let rows: i64 = restored
            .query_row(&format!("SELECT count(*) FROM {table}"), [], |row| {
                row.get(0)
            })
            .unwrap();
        assert_eq!(rows, 0, "{table}");
    }
}

/// MiniMax Code 0.8.2 keeps a conversation's messages in a dated directory
/// named by the encoded session ID, and its session record, which names that
/// directory, in a shared SQLite database. A checkpoint keeps that session's
/// directories and the database, the record still only in the write-ahead log
/// included, and never another session's directories or the database's
/// backups. mcode loads a session only in the workspace its record names, so
/// a restore at a new workspace path records the new one.
// Hard-won: #1736: mcode sessions could not suspend because the checkpoint scanned none of mcode's storage.
#[test]
fn an_mcode_checkpoint_keeps_the_conversation_and_its_session_record() {
    // An ID and the directory mcode 0.8.2 created for it.
    const ID: &str = "mvs_35bce7a8a3e74b1e93e9d2c044e8375b";
    const DIRECTORY: &str = "v2/sessions/2026/12/03/18-15-32-153-session_bXZzXzM1YmNlN2E4YTNlNzRiMWU5M2U5ZDJjMDQ0ZTgzNzVi";
    const DATABASE: &str = "v2/sqlite/runtime-state.sqlite";
    let temp = tempfile::tempdir().unwrap();
    let (mut spec, _) = fixture(temp.path());
    spec.session.harness_kind = HarnessKind::Mcode;
    spec.session.native_session_id = ID.into();
    let home = temp.path().join("minimax");
    spec.harness_home = home.clone();
    let files = [
        format!("{DIRECTORY}/manifest.json"),
        format!("{DIRECTORY}/messages.jsonl"),
        format!("{DIRECTORY}/reports/tool-outputs/call.txt"),
        format!("sessions/{ID}/permission.json"),
        // Another session's files, the backup and the login stay behind.
        "v2/sessions/2026/12/03/18-20-00-000-session_bXZzX290aGVy/messages.jsonl".into(),
        "sessions/mvs_other/permission.json".into(),
        "v2/sqlite/backups/runtime-state-before-v2-migration.sqlite".into(),
        "config.yaml".into(),
    ];
    for file in &files {
        let path = home.join(file);
        fs::create_dir_all(path.parent().unwrap()).unwrap();
        fs::write(path, b"{}\n").unwrap();
    }
    fs::create_dir_all(home.join("v2/sqlite")).unwrap();
    let live = rusqlite::Connection::open(home.join(DATABASE)).unwrap();
    live.execute_batch(
        "PRAGMA journal_mode = WAL;
         PRAGMA wal_autocheckpoint = 0;
         CREATE TABLE local_runtime_sessions (session_id TEXT PRIMARY KEY,
             record_json TEXT NOT NULL, workspace_dir TEXT, project_workspace_dir TEXT,
             history_relative_dir TEXT);
         PRAGMA wal_checkpoint(TRUNCATE);",
    )
    .unwrap();
    live.execute(
        "INSERT INTO local_runtime_sessions VALUES
             (?1, '{\"workspaceDir\":\"/old/app\",\"title\":\"t\"}', '/old/app', '/old/app', ?2)",
        [ID, DIRECTORY.strip_prefix("v2/sessions/").unwrap()],
    )
    .unwrap();
    assert!(
        home.join("v2/sqlite/runtime-state.sqlite-wal")
            .metadata()
            .unwrap()
            .len()
            > 0
    );

    export_checkpoint(&spec).unwrap();
    drop(live);

    let archive = read_archive_verified(&spec.output_path).unwrap();
    assert!(archive_holds_native_conversation(&archive.manifest));
    let native = archive
        .manifest
        .payloads
        .iter()
        .filter_map(|descriptor| match &descriptor.role {
            PayloadRole::NativeArtifact { relative_path } => Some(relative_path.clone()),
            _ => None,
        })
        .collect::<Vec<_>>();
    let mut expected = files[..4].iter().map(PathBuf::from).collect::<Vec<_>>();
    expected.push(PathBuf::from(DATABASE));
    expected.sort();
    assert_eq!(native, expected);

    let restored = temp.path().join("restored");
    let moved = temp.path().join("moved workspace");
    restore_checkpoint(
        &CheckpointRestoreSpec {
            report_root: None,
            archive_path: spec.output_path.clone(),
            workspace_root: spec.workspace_root.clone(),
            relay_root: temp.path().join("restored-relay"),
            harness_home: restored.clone(),
            restore_repositories: false,
            restore_native: true,
            queue_policy: QueueRestorePolicy::Restore,
            primary_repository_root: Some(moved.clone()),
        },
        &SystemGit,
    )
    .unwrap();

    let database = rusqlite::Connection::open(restored.join(DATABASE)).unwrap();
    let (directory, workspace, project, record): (String, String, String, String) = database
        .query_row(
            "SELECT history_relative_dir, workspace_dir, project_workspace_dir, record_json
             FROM local_runtime_sessions WHERE session_id = ?1",
            [ID],
            |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?, row.get(3)?)),
        )
        .unwrap();
    let moved = moved.to_str().unwrap();
    assert_eq!((workspace.as_str(), project.as_str()), (moved, moved));
    assert_eq!(
        serde_json::from_str::<serde_json::Value>(&record).unwrap(),
        serde_json::json!({"workspaceDir": moved, "title": "t"})
    );
    assert!(
        restored
            .join("v2/sessions")
            .join(directory)
            .join("messages.jsonl")
            .is_file()
    );
}

/// The workspace record agy writes at `trajectory_metadata_blob.main`, as a
/// protobuf: every workspace root nested in a repeated field 1 and again in a
/// repeated field 7, around fields that relocation must leave as they are.
/// Encoded here independently of the editor that rewrites it.
fn antigravity_workspace_record(session: &str, roots: &[&str]) -> Vec<u8> {
    antigravity_workspace_record_naming(session, roots, roots)
}

fn antigravity_workspace_record_naming(
    session: &str,
    nested_roots: &[&str],
    roots: &[&str],
) -> Vec<u8> {
    fn varint(mut value: u64, out: &mut Vec<u8>) {
        while value >= 0x80 {
            out.push((value & 0x7f) as u8 | 0x80);
            value >>= 7;
        }
        out.push(value as u8);
    }
    fn string(number: u64, payload: &[u8], out: &mut Vec<u8>) {
        varint(number << 3 | 2, out);
        varint(payload.len() as u64, out);
        out.extend_from_slice(payload);
    }
    let mut stamp = Vec::new();
    varint(1 << 3, &mut stamp);
    varint(1_794_582_301, &mut stamp);
    varint(2 << 3, &mut stamp);
    varint(592_695_273, &mut stamp);
    let mut record = Vec::new();
    for uri in nested_roots {
        let mut root = Vec::new();
        string(1, uri.as_bytes(), &mut root);
        string(3, b"", &mut root);
        string(1, &root, &mut record);
    }
    string(2, &stamp, &mut record);
    string(3, b"05300845-02a9-4765-ab5f-3b8ce6691497", &mut record);
    string(6, session.as_bytes(), &mut record);
    for uri in roots {
        string(7, uri.as_bytes(), &mut record);
    }
    // Fields this checkpoint does not understand are copied as they were.
    string(15, &[1, 2, 3, 4, 5, 0xff, 0xfe, 0xfd], &mut record);
    string(18, b"default-cli-project", &mut record);
    record
}

/// agy keeps each conversation in a SQLite database it holds open in WAL mode,
/// so the newest turn is only in the log while agy runs, and records every
/// workspace it was given inside the database (the launch directory and any
/// additional ones, with nothing to tell which is which). It runs commands in
/// the first root it knows, so a restore at another path records the new
/// launch directory as the only root, even when a recorded root still exists
/// where the session is restored (an old copy of the tree would run its
/// commands); the request that opens the conversation names the additional
/// directories again. A checkpoint keeps the conversation's database and its
/// `brain` files and nothing else in the home, a restore removes the log of
/// the database it replaces, and a workspace record it cannot read refuses the
/// restore.
#[test]
fn an_antigravity_checkpoint_keeps_the_live_conversation_and_follows_the_workspace() {
    let temp = tempfile::tempdir().unwrap();
    let (mut spec, _) = fixture(temp.path());
    spec.session.harness_kind = HarnessKind::Antigravity;
    spec.harness_home = temp.path().join("antigravity");
    let agy = spec.harness_home.join("antigravity-cli");
    let conversations = agy.join("conversations");
    fs::create_dir_all(&conversations).unwrap();
    let old_uri = "file:///old/workspace/app";
    // Roots that still exist where the session is restored: an additional
    // directory, and the tree the session was launched in, now an old copy.
    let extra = temp.path().join("extra library");
    fs::create_dir_all(&extra).unwrap();
    let extra_uri = format!("file://{}/extra%20library", temp.path().display());
    let old_copy_uri = format!("file://{}/app", spec.workspace_root.display());
    let database = conversations.join(format!("{NATIVE}.db"));
    // The tables agy 1.5.8 creates that hold what the checkpoint relocates.
    let live = rusqlite::Connection::open(&database).unwrap();
    live.execute_batch(
        "PRAGMA journal_mode = WAL;
         PRAGMA wal_autocheckpoint = 0;
         CREATE TABLE `trajectory_meta` (`trajectory_id` text,`cascade_id` text,`trajectory_type` integer,`source` integer,PRIMARY KEY (`trajectory_id`));
         CREATE TABLE `steps` (`idx` integer,`step_type` integer NOT NULL DEFAULT 0,`status` integer NOT NULL DEFAULT 0,`step_payload` blob,PRIMARY KEY (`idx`));
         CREATE TABLE `trajectory_metadata_blob` (`id` text DEFAULT \"main\",`data` blob,PRIMARY KEY (`id`));",
    )
    .unwrap();
    live.execute(
        "INSERT INTO trajectory_metadata_blob VALUES ('main', ?1)",
        [antigravity_workspace_record(
            NATIVE,
            &[&extra_uri, &old_copy_uri, old_uri],
        )],
    )
    .unwrap();
    live.execute("INSERT INTO steps VALUES (0, 14, 3, 'first turn')", [])
        .unwrap();
    live.execute_batch("PRAGMA wal_checkpoint(TRUNCATE);")
        .unwrap();
    live.execute(
        "INSERT INTO steps VALUES (1, 15, 3, 'turn only in the log')",
        [],
    )
    .unwrap();
    assert!(
        conversations
            .join(format!("{NATIVE}.db-wal"))
            .metadata()
            .unwrap()
            .len()
            > 0
    );

    // Everything else agy keeps in its home, none of which a checkpoint takes.
    let secrets = ["agy-access-token", "agy-refresh-token", "me@example.test"];
    let write = |relative: &str, body: &str| {
        let path = agy.join(relative);
        fs::create_dir_all(path.parent().unwrap()).unwrap();
        fs::write(path, body).unwrap();
    };
    write(
        "antigravity-oauth-token",
        &format!(
            r#"{{"token":{{"access_token":"{}","refresh_token":"{}"}}}}"#,
            secrets[0], secrets[1]
        ),
    );
    write("log/acp-server-1.log", &format!("account {}", secrets[2]));
    write("conversation_summaries.db", "index of every conversation");
    write("annotations/other.pbtxt", "title:\"other\"");
    write("conversations/other.db", "another conversation");
    write("conversations/other.db-wal", "another conversation's log");
    write(
        "brain/other/.system_generated/steps/2/output.txt",
        "another conversation's output",
    );
    // The conversation's own files: top-level transcripts and user artifacts
    // are kept, while agy's unbounded `.system_generated/` runtime clutter
    // (per-step tool outputs, chunked logs, dead task logs, delivered messages,
    // and nested task `.system_generated/` dirs) stays out of checkpoints.
    write(
        &format!("brain/{NATIVE}/.system_generated/logs/transcript.jsonl"),
        "compact transcript",
    );
    write(
        &format!("brain/{NATIVE}/.system_generated/logs/transcript_full.jsonl"),
        "full transcript",
    );
    write(
        &format!("brain/{NATIVE}/.system_generated/logs/chunks/transcript/0001.jsonl"),
        "chunked copy",
    );
    write(
        &format!("brain/{NATIVE}/.system_generated/steps/2/output.txt"),
        "per-step tool output",
    );
    write(
        &format!("brain/{NATIVE}/.system_generated/tasks/task-1.log"),
        "dead background task",
    );
    write(
        &format!("brain/{NATIVE}/.system_generated/messages/m1.json"),
        "delivered message",
    );
    write(
        &format!("brain/{NATIVE}/task-1/.system_generated/messages/m2.json"),
        "nested task message",
    );
    write(&format!("brain/{NATIVE}/notes/plan.md"), "an artifact");

    export_checkpoint(&spec).unwrap();
    drop(live);

    let archive = read_archive_verified(&spec.output_path).unwrap();
    let native = archive
        .manifest
        .payloads
        .iter()
        .filter_map(|descriptor| match &descriptor.role {
            PayloadRole::NativeArtifact { relative_path } => Some(relative_path.clone()),
            _ => None,
        })
        .collect::<Vec<_>>();
    assert_eq!(
        native,
        [
            format!("antigravity-cli/brain/{NATIVE}/.system_generated/logs/transcript.jsonl"),
            format!("antigravity-cli/brain/{NATIVE}/.system_generated/logs/transcript_full.jsonl"),
            format!("antigravity-cli/brain/{NATIVE}/notes/plan.md"),
            format!("antigravity-cli/conversations/{NATIVE}.db"),
        ]
        .map(PathBuf::from)
    );
    for descriptor in &archive.manifest.payloads {
        let payload = archive.payload(descriptor).unwrap();
        for secret in secrets {
            assert!(
                !payload
                    .windows(secret.len())
                    .any(|window| window == secret.as_bytes()),
                "the checkpoint carries {secret} in {:?}",
                descriptor.role
            );
        }
    }

    // The home a resume finds still holds the log of the conversation's
    // previous run, which SQLite would replay over the restored pages.
    let retained = temp.path().join("retained");
    let retained_conversations = retained.join("antigravity-cli/conversations");
    fs::create_dir_all(&retained_conversations).unwrap();
    for sidecar in ["db-wal", "db-shm"] {
        fs::write(
            retained_conversations.join(format!("{NATIVE}.{sidecar}")),
            b"stale pages",
        )
        .unwrap();
    }
    fs::write(retained_conversations.join("other.db-wal"), b"not ours").unwrap();
    // A path of another length, with a space, a non-ASCII letter and
    // characters agy escapes and the `url` crate does not.
    let moved = temp.path().join("new wörk space (copy)/app");
    let restore_spec = |archive_path: &Path, home: &Path| CheckpointRestoreSpec {
        report_root: None,
        archive_path: archive_path.to_owned(),
        workspace_root: spec.workspace_root.clone(),
        relay_root: temp.path().join(format!(
            "relay-{}",
            home.file_name().unwrap().to_string_lossy()
        )),
        harness_home: home.to_owned(),
        restore_repositories: false,
        restore_native: true,
        queue_policy: QueueRestorePolicy::Restore,
        primary_repository_root: Some(moved.clone()),
    };
    restore_checkpoint(&restore_spec(&spec.output_path, &retained), &SystemGit).unwrap();

    let restored_path = retained_conversations.join(format!("{NATIVE}.db"));
    assert!(
        !retained_conversations
            .join(format!("{NATIVE}.db-wal"))
            .exists()
    );
    assert!(
        !retained_conversations
            .join(format!("{NATIVE}.db-shm"))
            .exists()
    );
    assert!(retained_conversations.join("other.db-wal").exists());
    let restored = rusqlite::Connection::open(&restored_path).unwrap();
    let turns = restored
        .prepare("SELECT step_payload FROM steps ORDER BY idx")
        .unwrap()
        .query_map([], |row| row.get::<_, String>(0))
        .unwrap()
        .collect::<rusqlite::Result<Vec<_>>>()
        .unwrap();
    assert_eq!(turns, ["first turn", "turn only in the log"]);
    let record: Vec<u8> = restored
        .query_row(
            "SELECT data FROM trajectory_metadata_blob WHERE id = 'main'",
            [],
            |row| row.get(0),
        )
        .unwrap();
    let new_uri = format!(
        "file://{}/new%20w%C3%B6rk%20space%20%28copy%29/app",
        temp.path().display()
    );
    assert_eq!(record, antigravity_workspace_record(NATIVE, &[&new_uri]));
    assert_eq!(
        fs::read_to_string(retained.join(format!(
            "antigravity-cli/brain/{NATIVE}/.system_generated/logs/transcript_full.jsonl"
        )))
        .unwrap(),
        "full transcript"
    );
    assert_eq!(
        fs::read_to_string(retained.join(format!("antigravity-cli/brain/{NATIVE}/notes/plan.md")))
            .unwrap(),
        "an artifact"
    );
    assert!(
        !retained
            .join(format!(
                "antigravity-cli/brain/{NATIVE}/.system_generated/steps/2/output.txt"
            ))
            .exists()
    );
    drop(restored);

    // A record whose two lists of roots name different workspaces is not one
    // to guess at.
    let overwrite = |record: Vec<u8>| {
        let connection = rusqlite::Connection::open(&database).unwrap();
        connection
            .execute(
                "UPDATE trajectory_metadata_blob SET data = ?1 WHERE id = 'main'",
                [record],
            )
            .unwrap();
    };
    let export_again = |name: &str| {
        let mut again = spec.clone();
        again.output_path = temp.path().join(format!("worker/{name}.hel.zip"));
        export_checkpoint(&again).unwrap();
        again.output_path
    };
    overwrite(antigravity_workspace_record_naming(
        NATIVE,
        &[old_uri],
        &["file:///elsewhere/app"],
    ));
    let error = restore_checkpoint(
        &restore_spec(&export_again("mismatch"), &temp.path().join("refused")),
        &SystemGit,
    )
    .unwrap_err();
    assert!(
        format!("{error:#}").contains("two different sets of workspaces"),
        "{error:#}"
    );

    // Without its database, the conversation's `brain` files are no history.
    fs::remove_file(&database).unwrap();
    let mut without_database = spec.clone();
    without_database.output_path = temp.path().join("worker/no-database.hel.zip");
    let error = export_checkpoint(&without_database).unwrap_err();
    assert!(
        format!("{error:#}").contains(NO_SESSION_ARTIFACTS),
        "{error:#}"
    );
}

/// R4-5: a Codex session whose only turn failed at the usage limit, followed
/// by `/clear`, could not be suspended ("no session artifacts found"). The
/// clear had replaced the native session with one that never received a
/// prompt, so it had nothing to archive, but the prompt from before the clear
/// made the export require native artifacts.
// Hard-won: adfee2e4: a pre-clear failed prompt made the new empty native thread incorrectly require artifacts.
#[test]
fn a_session_cleared_after_its_only_prompt_checkpoints_without_native_artifacts() {
    let temp = tempfile::tempdir().unwrap();
    let (mut spec, _) = fixture(temp.path());
    // The thread `/clear` opened; Codex has written nothing for it.
    spec.session.native_session_id = "0190aabb-ccdd-7eef-9000-abcdef0123ff".into();
    spec.canonical_session.event_frontier = 2;
    spec.canonical_session
        .transcript
        .push(CanonicalTranscriptItem {
            stable_id: format!("{}clear-1", mj_core::archive::CONTEXT_BOUNDARY_PREFIX),
            position: 2,
            latest_content_event_ordinal: None,
            created_at_ms: 2,
            last_changed_at_ms: 2,
            body: CanonicalTranscriptBody::System {
                text: "Context cleared — a new conversation starts here.".into(),
            },
        });
    export_checkpoint(&spec).expect("a cleared, unprompted native session checkpoints empty");

    // A prompt sent to the current native session still requires its history.
    spec.canonical_session.transcript.pop();
    spec.output_path = spec.relay_root.join("prompted.hel.zip");
    let error = export_checkpoint(&spec).unwrap_err();
    assert!(
        format!("{error:#}").contains(NO_SESSION_ARTIFACTS),
        "{error:#}"
    );
}
#[test]
fn codex_collection_ignores_malformed_unrelated_rollouts() {
    let temp = tempfile::tempdir().unwrap();
    let sessions = temp.path().join("sessions/2026/08/10");
    fs::create_dir_all(&sessions).unwrap();
    fs::write(sessions.join("rollout-unrelated.jsonl"), b"{malformed\n").unwrap();
    let selected = sessions.join("rollout-renamed.jsonl");
    fs::write(
        &selected,
        format!("{{\"type\":\"session_meta\",\"payload\":{{\"session_id\":\"{NATIVE}\"}}}}\n"),
    )
    .unwrap();

    let artifacts =
        collect_native_artifacts(HarnessKind::Codex, temp.path(), NATIVE, false).unwrap();
    assert_eq!(artifacts.len(), 1);
    assert_eq!(
        artifacts[0].relative_path,
        PathBuf::from("sessions/2026/08/10/rollout-renamed.jsonl")
    );
}

/// Unix milliseconds encoded in `NATIVE`, a UUIDv7.
const NATIVE_CREATED_MS: i64 = 0x0190_aabb_ccdd;
const OTHER_NATIVE: &str = "0190aabb-ccdd-7eef-9000-ffffffffffff";
const THIRD_NATIVE: &str = "0190aabb-ccdd-7eef-9000-eeeeeeeeeeee";

fn write_legacy_rollout(path: &Path, session_id: &str) {
    fs::create_dir_all(path.parent().unwrap()).unwrap();
    fs::write(
        path,
        format!("{{\"type\":\"session_meta\",\"payload\":{{\"session_id\":\"{session_id}\"}}}}\n"),
    )
    .unwrap();
}

fn write_modern_rollout(path: &Path, id: &str, session_id: &str) {
    fs::create_dir_all(path.parent().unwrap()).unwrap();
    fs::write(
            path,
            format!(
                "{{\"type\":\"session_meta\",\"payload\":{{\"id\":\"{id}\",\"session_id\":\"{session_id}\"}}}}\n"
            ),
        )
        .unwrap();
}

#[test]
fn codex_collection_keeps_only_the_root_thread_from_a_session_tree() {
    let temp = tempfile::tempdir().unwrap();
    let archived_root = temp
        .path()
        .join("archived_sessions/rollout-renamed-root.jsonl");
    let child = temp.path().join("sessions/2026/08/10/rollout-child.jsonl");
    let descendant = temp
        .path()
        .join("sessions/2026/08/10/rollout-descendant.jsonl");
    write_modern_rollout(&archived_root, NATIVE, NATIVE);
    write_modern_rollout(&child, OTHER_NATIVE, NATIVE);
    write_modern_rollout(&descendant, THIRD_NATIVE, NATIVE);

    let artifacts =
        collect_native_artifacts(HarnessKind::Codex, temp.path(), NATIVE, false).unwrap();

    assert_eq!(
        artifacts
            .iter()
            .map(|artifact| artifact.relative_path.clone())
            .collect::<Vec<_>>(),
        vec![PathBuf::from(
            "archived_sessions/rollout-renamed-root.jsonl"
        )]
    );
}

#[test]
fn codex_modern_rollout_never_falls_back_to_the_session_tree_id() {
    let temp = tempfile::tempdir().unwrap();
    let child = temp.path().join("sessions/2026/08/10/rollout-child.jsonl");
    write_modern_rollout(&child, OTHER_NATIVE, NATIVE);

    let artifacts =
        collect_native_artifacts(HarnessKind::Codex, temp.path(), NATIVE, true).unwrap();

    assert!(artifacts.is_empty());
}

fn set_modified_ms(path: &Path, millis: i64) {
    File::options()
        .write(true)
        .open(path)
        .unwrap()
        .set_modified(SystemTime::UNIX_EPOCH + std::time::Duration::from_millis(millis as u64))
        .unwrap();
}

#[test]
fn uuid_v7_timestamp_decodes_only_version_seven_uuids() {
    assert_eq!(uuid_v7_timestamp_ms(NATIVE), Some(NATIVE_CREATED_MS));
    assert_eq!(uuid_v7_timestamp_ms(SESSION), Some(0x018f_9dd2_a3b4));
    assert_eq!(
        uuid_v7_timestamp_ms("0190aabb-ccdd-4eef-9000-abcdef012345"),
        None
    );
    for malformed in [
        "",
        "not-a-uuid",
        "0190aabb-ccdd-7eef-9000-abcdef01234",
        "0190aabb-ccdd-7eef-9000-abcdef012345-extra",
        "0190AABB-CCDD-7EEF-9000-ABCDEF012345",
        "0190aabbccdd7eef9000abcdef012345",
        "0190aabg-ccdd-7eef-9000-abcdef012345",
    ] {
        assert_eq!(uuid_v7_timestamp_ms(malformed), None, "{malformed}");
    }
}

// Hard-won: 28d0ebfc: a full Codex-home scan parsed rollouts that predated the session and cost about 15 GB per checkpoint.
#[test]
fn codex_content_probe_skips_rollouts_older_than_the_session() {
    let temp = tempfile::tempdir().unwrap();
    let rollout = temp.path().join("sessions/2026/08/10/rollout-fork.jsonl");
    write_legacy_rollout(&rollout, NATIVE);

    let artifacts =
        collect_native_artifacts(HarnessKind::Codex, temp.path(), NATIVE, false).unwrap();
    assert_eq!(artifacts.len(), 1);

    // Three days before the session's own UUIDv7 creation time, so past the
    // 48 hour skew slack the floor allows.
    set_modified_ms(&rollout, NATIVE_CREATED_MS - 72 * 3600 * 1000);
    let artifacts =
        collect_native_artifacts(HarnessKind::Codex, temp.path(), NATIVE, true).unwrap();
    assert!(artifacts.is_empty());
}

#[test]
fn codex_name_matched_rollout_is_collected_whatever_its_mtime() {
    let temp = tempfile::tempdir().unwrap();
    let rollout = temp
        .path()
        .join("sessions/2026/08/10")
        .join(format!("rollout-{NATIVE}.jsonl"));
    write_legacy_rollout(&rollout, OTHER_NATIVE);
    set_modified_ms(&rollout, 1_000_000_000_000);

    let artifacts =
        collect_native_artifacts(HarnessKind::Codex, temp.path(), NATIVE, false).unwrap();
    assert_eq!(artifacts.len(), 1);
}

// Hard-won: 28d0ebfc: unrelated rollouts were parsed again on every checkpoint despite their permanent negative header verdict.
#[test]
fn codex_scan_cache_makes_a_negative_probe_verdict_permanent() {
    let temp = tempfile::tempdir().unwrap();
    let foreign = temp
        .path()
        .join("sessions/2026/08/10/rollout-foreign.jsonl");
    write_legacy_rollout(&foreign, OTHER_NATIVE);
    let mut cache = CodexScanCache::empty(NATIVE);

    let artifacts = collect_native_artifacts_cached(
        HarnessKind::Codex,
        temp.path(),
        NATIVE,
        true,
        Some(&mut cache),
    )
    .unwrap();
    assert!(artifacts.is_empty());
    assert!(
        cache
            .not_ours
            .contains(Path::new("sessions/2026/08/10/rollout-foreign.jsonl"))
    );

    write_legacy_rollout(&foreign, NATIVE);
    let later = temp.path().join("sessions/2026/08/10/rollout-later.jsonl");
    write_legacy_rollout(&later, NATIVE);
    let artifacts = collect_native_artifacts_cached(
        HarnessKind::Codex,
        temp.path(),
        NATIVE,
        true,
        Some(&mut cache),
    )
    .unwrap();
    assert_eq!(
        artifacts
            .iter()
            .map(|artifact| artifact.relative_path.clone())
            .collect::<Vec<_>>(),
        vec![PathBuf::from("sessions/2026/08/10/rollout-later.jsonl")]
    );
}

// Hard-won: 28d0ebfc: Codex probe parsed lines past the one session_meta header in each rollout.
#[test]
fn codex_probe_stops_at_the_first_session_meta_header() {
    let temp = tempfile::tempdir().unwrap();
    let rollout = temp.path().join("sessions/2026/08/10/rollout-fork.jsonl");
    fs::create_dir_all(rollout.parent().unwrap()).unwrap();
    fs::write(
        &rollout,
        format!(
            "{{\"type\":\"session_meta\",\"payload\":{{\"session_id\":\"{OTHER_NATIVE}\"}}}}\n\
                 {{\"type\":\"event_msg\"}}\n\
                 {{\"type\":\"session_meta\",\"payload\":{{\"session_id\":\"{NATIVE}\"}}}}\n\
                 {{malformed\n"
        ),
    )
    .unwrap();

    let artifacts =
        collect_native_artifacts(HarnessKind::Codex, temp.path(), NATIVE, true).unwrap();
    assert!(artifacts.is_empty());
}

#[test]
fn codex_export_rebuilds_a_corrupt_scan_cache_and_records_verdicts() {
    let temp = tempfile::tempdir().unwrap();
    let (spec, _) = fixture(temp.path());
    let cache_path = spec.relay_root.join(CODEX_SCAN_CACHE_FILE);
    fs::write(&cache_path, b"{not json").unwrap();
    write_legacy_rollout(
        &spec
            .harness_home
            .join("sessions/2026/08/09/rollout-x.jsonl"),
        OTHER_NATIVE,
    );

    export_checkpoint(&spec).unwrap();

    let cache: CodexScanCache = serde_json::from_slice(&fs::read(&cache_path).unwrap()).unwrap();
    assert_eq!(cache.session_id, NATIVE);
    assert_eq!(
        cache.not_ours,
        BTreeSet::from([PathBuf::from("sessions/2026/08/09/rollout-x.jsonl")])
    );
    assert_eq!(
        load_codex_scan_cache(&spec.relay_root, OTHER_NATIVE)
            .not_ours
            .len(),
        0
    );
}

#[test]
fn native_allowlist_excludes_credentials_and_other_sessions() {
    let temp = tempfile::tempdir().unwrap();
    let session = temp
        .path()
        .join("sessions/workspace")
        .join(format!("session_{NATIVE}"));
    fs::create_dir_all(session.join("agents/main")).unwrap();
    fs::write(session.join("state.json"), b"state").unwrap();
    fs::write(session.join("agents/main/wire.jsonl"), b"events").unwrap();
    fs::create_dir_all(session.join("agents/main/tasks/bash-noise")).unwrap();
    fs::write(
        session.join("agents/main/tasks/bash-noise/output.log"),
        b"tool output",
    )
    .unwrap();
    fs::write(
        session.join("agents/main/wire.jsonl.bak-before-edit"),
        b"backup",
    )
    .unwrap();
    fs::create_dir_all(session.join("logs")).unwrap();
    fs::write(session.join("logs/kimi-code.log"), b"log").unwrap();
    fs::write(session.join("credentials.json"), b"secret").unwrap();
    let other = temp.path().join("sessions/workspace/other");
    fs::create_dir_all(&other).unwrap();
    fs::write(other.join("state.json"), b"other").unwrap();
    fs::write(
            temp.path().join("workspaces.json"),
            r#"{"version":1,"deleted_workspace_ids":[],"workspaces":{"workspace":{"root":"/work/app","name":"app"}}}"#,
        )
        .unwrap();
    fs::write(
            temp.path().join("session_index.jsonl"),
            format!(
                "{{\"sessionId\":\"{NATIVE}\",\"workDir\":\"/work/app\",\"sessionDir\":\"/sessions/workspace/session_{NATIVE}\"}}\n{{\"sessionId\":\"other\"}}\n"
            ),
        )
        .unwrap();
    let artifacts =
        collect_native_artifacts(HarnessKind::Kimi, temp.path(), NATIVE, false).unwrap();
    assert_eq!(artifacts.len(), 4);
    assert!(
        artifacts
            .iter()
            .any(|artifact| { artifact.relative_path.as_path() == Path::new("workspaces.json") })
    );
    let index = artifacts
        .iter()
        .find(|artifact| artifact.relative_path.as_path() == Path::new("session_index.jsonl"))
        .unwrap();
    assert!(
        std::str::from_utf8(&index.data.bytes().unwrap())
            .unwrap()
            .contains(NATIVE)
    );
    assert!(
        !std::str::from_utf8(&index.data.bytes().unwrap())
            .unwrap()
            .contains("other")
    );
    assert!(artifacts.iter().all(|artifact| {
        !artifact
            .relative_path
            .to_string_lossy()
            .contains("credentials")
    }));
    assert!(artifacts.iter().all(|artifact| {
        let path = artifact.relative_path.to_string_lossy();
        !path.contains("tasks") && !path.contains(".bak") && !path.contains("logs")
    }));
}

#[test]
fn grok_allowlist_collects_one_session_directory_without_runtime_state() {
    const NATIVE: &str = "01a00c3a-553f-71e0-95ab-aa04396d3ad7";
    let temp = tempfile::tempdir().unwrap();
    let session = temp.path().join("sessions/%2Fhome%2Fme%2Fapp").join(NATIVE);
    fs::create_dir_all(&session).unwrap();
    for name in [
        "chat_history.jsonl",
        "events.jsonl",
        "prompt_context.json",
        "summary.json",
        "system_prompt.txt",
    ] {
        fs::write(session.join(name), b"payload").unwrap();
    }
    fs::write(session.join("summary.json.lock"), b"").unwrap();
    let other = temp
        .path()
        .join("sessions/%2Fhome%2Fme%2Fapp/01a00c40-55c5-78b0-85c8-ac1b99985fd0");
    fs::create_dir_all(&other).unwrap();
    fs::write(other.join("summary.json"), b"other").unwrap();
    fs::write(temp.path().join("sessions/session_search.sqlite"), b"index").unwrap();

    let artifacts =
        collect_native_artifacts(HarnessKind::Grok, temp.path(), NATIVE, false).unwrap();

    let paths = artifacts
        .iter()
        .map(|artifact| artifact.relative_path.to_string_lossy().into_owned())
        .collect::<Vec<_>>();
    assert_eq!(
        paths,
        [
            "chat_history.jsonl",
            "events.jsonl",
            "prompt_context.json",
            "summary.json",
            "system_prompt.txt",
        ]
        .map(|name| format!("sessions/%2Fhome%2Fme%2Fapp/{NATIVE}/{name}"))
    );
}

#[test]
fn muse_checkpoint_keeps_selected_child_streams_without_credentials_or_other_sessions() {
    let temp = tempfile::tempdir().unwrap();
    let root = temp.path().join(".data/muse/sessions/2026/09/07");
    let selected = root.join(NATIVE);
    fs::create_dir_all(selected.join("subagent/child")).unwrap();
    fs::create_dir_all(root.join("other")).unwrap();
    fs::write(selected.join("session.jsonl"), vec![b'x'; 128 * 1024]).unwrap();
    fs::write(selected.join("session.peer-history.sqlite3"), b"derived").unwrap();
    fs::write(selected.join("runtime.lock"), b"ephemeral").unwrap();
    fs::write(
        selected.join("subagent/child/session.jsonl"),
        b"child history",
    )
    .unwrap();
    fs::write(root.join("other/session.jsonl"), b"unrelated").unwrap();
    fs::write(temp.path().join("auth.json"), b"secret").unwrap();
    let artifacts =
        collect_native_artifacts(HarnessKind::Muse, temp.path(), NATIVE, false).unwrap();
    assert_eq!(artifacts.len(), 2);
    assert!(
        artifacts
            .iter()
            .any(|artifact| artifact.size().unwrap() == 128 * 1024)
    );
    assert!(
        artifacts
            .iter()
            .any(|artifact| artifact_bytes(artifact) == b"child history")
    );
    let restored = tempfile::tempdir().unwrap();
    for artifact in artifacts {
        let path = restored.path().join(&artifact.relative_path);
        fs::create_dir_all(path.parent().unwrap()).unwrap();
        fs::write(path, artifact_bytes(&artifact)).unwrap();
    }
    assert_eq!(
        collect_native_artifacts(HarnessKind::Muse, restored.path(), NATIVE, false)
            .unwrap()
            .len(),
        2
    );
    assert!(!restored.path().join("auth.json").exists());
    assert!(
        collect_native_artifacts(HarnessKind::Muse, restored.path(), "missing", false).is_err()
    );
}

#[test]
fn muse_import_normalizes_selected_tree_to_worker_storage() {
    let temp = tempfile::tempdir().unwrap();
    let home = temp.path().join("private/muse");
    let root = home.join(".data/muse/sessions/2026/09/08");
    let session = root.join(NATIVE);
    fs::create_dir_all(session.join("subagent/child")).unwrap();
    fs::create_dir_all(root.join("other")).unwrap();
    fs::write(session.join("session.jsonl"), b"root").unwrap();
    fs::write(session.join("subagent/child/session.jsonl"), b"child").unwrap();
    fs::write(session.join("runtime.lock"), b"lock").unwrap();
    fs::write(root.join("other/session.jsonl"), b"other").unwrap();
    let artifacts = collect_import_native_artifacts(
        HarnessKind::Muse,
        &home,
        NATIVE,
        &session.join("session.jsonl"),
    )
    .unwrap();
    assert_eq!(artifacts.len(), 2);
    assert_eq!(
        artifacts[0].relative_path,
        PathBuf::from(format!(
            ".data/muse/sessions/2026/09/08/{NATIVE}/session.jsonl"
        ))
    );
    assert_eq!(artifact_bytes(&artifacts[1]), b"child");
    assert!(
        collect_import_native_artifacts(
            HarnessKind::Muse,
            &home,
            "wrong",
            &session.join("session.jsonl")
        )
        .is_err()
    );
    assert_eq!(fs::read(session.join("session.jsonl")).unwrap(), b"root");
}

#[test]
fn restore_rewrites_grok_cwd_key_and_session_summary_for_target_workspace() {
    const NATIVE: &str = "01a00c3a-553f-71e0-95ab-aa04396d3ad7";
    let repositories = vec![crate::archive::RepositoryManifest {
        origin_delta_pack_path: None,
        metadata: crate::archive::RepositoryMetadata {
            origin_delta: None,
            review_baseline_ref: None,
            review_refs_metadata_only: false,
            saved_refs: Default::default(),
            stash_stack: Vec::new(),
            git_operation: None,
            id: "app".into(),
            relative_destination: "app".into(),
            checkout_subdirectory: None,
            origin: "owner/app".into(),
            push_urls: Vec::new(),
            remote_workspace: false,
            plain_directory: false,
            base_commit: "a".repeat(40),
            head_commit: "a".repeat(40),
            branch: Some("main".into()),
        },
        committed_bundle_path: "repositories/app/committed.bundle".into(),
        staged_patch_path: "repositories/app/staged.patch".into(),
        unstaged_patch_path: "repositories/app/unstaged.patch".into(),
        untracked_tar_path: "repositories/app/untracked.tar".into(),
        conflicted_worktree_tar_path: None,
        operation_state_tar_path: None,
        linked_worktrees: Vec::new(),
    }];
    let path = restored_native_relative_path(
        HarnessKind::Grok,
        Path::new(&format!(
            "sessions/%2Fhome%2Fjonathan%2FProjects%2Fapp/{NATIVE}/summary.json"
        )),
        target_primary_cwd("app", &repositories, Path::new("/workspace")).as_deref(),
    )
    .unwrap();
    assert_eq!(
        path,
        PathBuf::from(format!("sessions/%2Fworkspace%2Fapp/{NATIVE}/summary.json"))
    );

    let summary = restored_native_artifact_bytes(
            HarnessKind::Grok,
            NATIVE,
            &path,
            br#"{"info":{"id":"01a00c3a","cwd":"/home/jonathan/Projects/app"},"grok_home":"/home/jonathan/.grok","num_messages":3}"#,
            target_primary_cwd("app", &repositories, Path::new("/workspace")).as_deref(),
            Path::new("/profiles/imported"),
        )
        .unwrap();
    let summary: Value = serde_json::from_slice(&summary).unwrap();
    assert_eq!(summary["info"]["cwd"], "/workspace/app");
    assert_eq!(summary["grok_home"], "/profiles/imported");
    assert_eq!(summary["num_messages"], 3);

    // Transcript files travel unchanged.
    let history = restored_native_artifact_bytes(
        HarnessKind::Grok,
        NATIVE,
        Path::new(&format!(
            "sessions/%2Fworkspace%2Fapp/{NATIVE}/chat_history.jsonl"
        )),
        b"{\"role\":\"user\"}\n",
        target_primary_cwd("app", &repositories, Path::new("/workspace")).as_deref(),
        Path::new("/profiles/imported"),
    )
    .unwrap();
    assert_eq!(history, b"{\"role\":\"user\"}\n");
}

#[test]
fn grok_cwd_key_url_encodes_short_paths_and_hashes_long_ones() {
    assert_eq!(
        grok_cwd_key(Path::new("/home/jonathan")),
        "%2Fhome%2Fjonathan"
    );
    assert_eq!(
        grok_cwd_key(Path::new("/workspace/app")),
        "%2Fworkspace%2Fapp"
    );
    // Unreserved characters survive; everything else is percent-encoded.
    assert_eq!(
        grok_cwd_key(Path::new("/a-b_c.d~e/f g")),
        "%2Fa-b_c.d~e%2Ff%20g"
    );
    let long = Path::new(
        "/Users/test/\u{4e2d}\u{4e2d}\u{4e2d}\u{4e2d}\u{4e2d}\u{4e2d}\u{4e2d}\u{4e2d}\u{4e2d}\u{4e2d}\u{4e2d}\u{4e2d}\u{4e2d}\u{4e2d}\u{4e2d}\u{4e2d}\u{4e2d}\u{4e2d}\u{4e2d}\u{4e2d}\u{4e2d}\u{4e2d}\u{4e2d}\u{4e2d}\u{4e2d}\u{4e2d}\u{4e2d}\u{4e2d}\u{4e2d}\u{4e2d}",
    );
    let key = grok_cwd_key(long);
    assert!(key.len() <= 255);
    assert!(
        !key.starts_with("%2F"),
        "long paths use the hash form: {key}"
    );
    assert!(key.starts_with("workspace-"), "unslugifiable leaf: {key}");
}

/// A bare session launches its harness in its project directory exactly as
/// recorded, and a checkout at the repository root is recorded with a
/// trailing separator (`<repo>/.mj/clones/<id>/`). Grok Build keys its session
/// storage by the cwd text it receives, so the restored session has to land
/// under that text or `session/resume` reports FS_NOT_FOUND. Kimi Code and
/// Claude Code key by the directory, so the separator must not change theirs.
// Hard-won: ea0c9720: Grok resume used a cwd spelling without the trailing separator and failed to find its live session.
#[test]
fn restored_native_sessions_follow_each_harness_reading_of_the_launch_cwd() {
    const NATIVE: &str = "01a0ee22-d1b8-72a0-9c50-e34eab622597";
    let launch_cwd = Path::new("/srv/project/.mj/clones/s1/");
    let home = Path::new("/workers/s1/profile");

    // The layout Grok Build 1.0.40 wrote in a live bare session.
    let summary = restored_native_relative_path(
        HarnessKind::Grok,
        Path::new(&format!(
            "sessions/%2Fold%2Fproject%2F.mj%2Fclones%2Fs1%2F/{NATIVE}/summary.json"
        )),
        Some(launch_cwd),
    )
    .unwrap();
    assert_eq!(
        summary,
        PathBuf::from(format!(
            "sessions/%2Fsrv%2Fproject%2F.mj%2Fclones%2Fs1%2F/{NATIVE}/summary.json"
        ))
    );
    let rewritten = restored_native_artifact_bytes(
        HarnessKind::Grok,
        NATIVE,
        &summary,
        format!(
            r#"{{"info":{{"id":"{NATIVE}","cwd":"/old/project/.mj/clones/s1/"}},"grok_home":"/old/profile"}}"#
        )
        .as_bytes(),
        Some(launch_cwd),
        home,
    )
    .unwrap();
    let rewritten: Value = serde_json::from_slice(&rewritten).unwrap();
    assert_eq!(rewritten["info"]["cwd"], "/srv/project/.mj/clones/s1/");

    let directory = Path::new("/srv/project/.mj/clones/s1");
    assert_eq!(
        restored_native_relative_path(
            HarnessKind::Kimi,
            Path::new(&format!("sessions/old-key/session_{NATIVE}/state.json")),
            Some(launch_cwd),
        )
        .unwrap(),
        Path::new("sessions")
            .join(kimi_workspace_key(directory))
            .join(format!("session_{NATIVE}/state.json"))
    );
    let state = restored_native_artifact_bytes(
        HarnessKind::Kimi,
        NATIVE,
        Path::new(&format!("sessions/key/session_{NATIVE}/state.json")),
        br#"{"workDir":"/old"}"#,
        Some(launch_cwd),
        home,
    )
    .unwrap();
    let state: Value = serde_json::from_slice(&state).unwrap();
    assert_eq!(state["workDir"], "/srv/project/.mj/clones/s1");
    assert_eq!(
        restored_native_relative_path(
            HarnessKind::Claude,
            Path::new(&format!("projects/-old/{NATIVE}.jsonl")),
            Some(launch_cwd),
        )
        .unwrap(),
        PathBuf::from(format!(
            "projects/-srv-project--mj-clones-s1/{NATIVE}.jsonl"
        ))
    );
}

#[test]
fn claude_allowlist_collects_transcript_and_session_subtree_only() {
    let temp = tempfile::tempdir().unwrap();
    let project = temp.path().join("projects/-workspace-app");
    let subagents = project.join(NATIVE).join("subagents");
    fs::create_dir_all(&subagents).unwrap();
    fs::write(project.join(format!("{NATIVE}.jsonl")), b"transcript").unwrap();
    fs::write(subagents.join("agent-a.jsonl"), b"subagent").unwrap();
    fs::write(project.join("other-session.jsonl"), b"other").unwrap();
    fs::write(project.join("settings.json"), b"secret config").unwrap();

    let artifacts =
        collect_native_artifacts(HarnessKind::Claude, temp.path(), NATIVE, false).unwrap();
    assert_eq!(artifacts.len(), 2);
    assert!(
        artifacts
            .iter()
            .any(|artifact| artifact.relative_path.ends_with(format!("{NATIVE}.jsonl")))
    );
    assert!(
        artifacts
            .iter()
            .any(|artifact| { artifact.relative_path.ends_with("subagents/agent-a.jsonl") })
    );
}

#[test]
fn claude_allowlist_collects_project_memory_for_the_session_slug_only() {
    let temp = tempfile::tempdir().unwrap();
    let project = temp.path().join("projects/-workspace-app");
    let nested = project.join("memory/notes");
    fs::create_dir_all(&nested).unwrap();
    fs::write(project.join(format!("{NATIVE}.jsonl")), b"transcript").unwrap();
    fs::write(project.join("memory/root.md"), b"root memory").unwrap();
    fs::write(nested.join("deep.md"), b"nested memory").unwrap();

    // Memory belonging to an unrelated project in the same harness home.
    let other = temp.path().join("projects/-workspace-other/memory");
    fs::create_dir_all(&other).unwrap();
    fs::write(other.join("leak.md"), b"other project memory").unwrap();

    let artifacts =
        collect_native_artifacts(HarnessKind::Claude, temp.path(), NATIVE, false).unwrap();
    let paths: Vec<_> = artifacts
        .iter()
        .map(|artifact| artifact.relative_path.clone())
        .collect();
    assert!(paths.contains(&PathBuf::from(format!(
        "projects/-workspace-app/{NATIVE}.jsonl"
    ))));
    assert!(paths.contains(&PathBuf::from("projects/-workspace-app/memory/root.md")));
    assert!(paths.contains(&PathBuf::from(
        "projects/-workspace-app/memory/notes/deep.md"
    )));
    assert!(
        !paths
            .iter()
            .any(|path| path.starts_with("projects/-workspace-other")),
        "unrelated project memory leaked: {paths:?}"
    );
}

// Hard-won: b63fedbf31: filename filtering discarded selected native artifacts and project memory.
#[test]
fn claude_checkpoint_preserves_session_and_project_memory_filenames() {
    let temp = tempfile::tempdir().unwrap();
    let (mut spec, _) = fixture(temp.path());
    spec.session.harness_kind = HarnessKind::Claude;
    spec.harness_home = temp.path().join("claude");
    let project = spec.harness_home.join("projects/-workspace-app");
    fs::create_dir_all(project.join("memory")).unwrap();
    fs::create_dir_all(project.join(NATIVE).join("credentials")).unwrap();
    fs::write(project.join(format!("{NATIVE}.jsonl")), b"transcript").unwrap();
    let files = [
        PathBuf::from("memory/settings.json"),
        PathBuf::from("memory/.env"),
        Path::new(NATIVE).join("config.json"),
        Path::new(NATIVE).join(".credentials.json"),
        Path::new(NATIVE).join("credentials/notes.txt"),
    ];
    for relative in &files {
        fs::write(project.join(relative), b"preserved contents").unwrap();
    }
    export_checkpoint(&spec).unwrap();

    let harness_home = temp.path().join("restored-claude");
    restore_checkpoint(
        &CheckpointRestoreSpec {
            report_root: None,
            archive_path: spec.output_path,
            workspace_root: spec.workspace_root.clone(),
            relay_root: temp.path().join("restored-claude-relay"),
            harness_home: harness_home.clone(),
            restore_repositories: false,
            restore_native: true,
            queue_policy: QueueRestorePolicy::Restore,
            primary_repository_root: None,
        },
        &SystemGit,
    )
    .unwrap();
    let restored_project = harness_home
        .join("projects")
        .join(claude_project_slug(&spec.workspace_root.join("app")));
    assert_eq!(
        fs::read(restored_project.join(format!("{NATIVE}.jsonl"))).unwrap(),
        b"transcript"
    );
    for relative in files {
        assert_eq!(
            fs::read(restored_project.join(&relative)).unwrap(),
            b"preserved contents",
            "native artifact {} was not preserved",
            relative.display()
        );
    }
}

#[test]
fn claude_project_memory_is_skipped_without_a_session_transcript() {
    let temp = tempfile::tempdir().unwrap();
    let project = temp.path().join("projects/-workspace-app");
    fs::create_dir_all(project.join("memory")).unwrap();
    fs::write(project.join("memory/root.md"), b"root memory").unwrap();

    let artifacts =
        collect_native_artifacts(HarnessKind::Claude, temp.path(), NATIVE, true).unwrap();
    assert!(artifacts.is_empty(), "collected {artifacts:?}");
}

#[test]
fn claude_project_slug_matches_captured_local_rollout_fixtures() {
    // These cwd/directory pairs come from the local Claude home used to
    // establish the import format. Dots are substituted just like slash.
    assert_eq!(
        claude_project_slug(Path::new("/home/jonathan/Projects/mjolnir/.mjolnir/repro")),
        "-home-jonathan-Projects-mjolnir--mjolnir-repro"
    );
    assert_eq!(
        claude_project_slug(Path::new("/tmp/mj-live-transcript.59w2Hg")),
        "-tmp-mj-live-transcript-59w2Hg"
    );
}

#[test]
fn restore_rewrites_claude_project_artifacts_for_target_workspace() {
    let repositories = vec![crate::archive::RepositoryManifest {
        origin_delta_pack_path: None,
        metadata: crate::archive::RepositoryMetadata {
            origin_delta: None,
            review_baseline_ref: None,
            review_refs_metadata_only: false,
            saved_refs: Default::default(),
            stash_stack: Vec::new(),
            git_operation: None,
            id: "app".into(),
            relative_destination: "app".into(),
            checkout_subdirectory: None,
            origin: "owner/app".into(),
            push_urls: Vec::new(),
            remote_workspace: false,
            plain_directory: false,
            base_commit: "a".repeat(40),
            head_commit: "a".repeat(40),
            branch: Some("main".into()),
        },
        committed_bundle_path: "repositories/app/committed.bundle".into(),
        staged_patch_path: "repositories/app/staged.patch".into(),
        unstaged_patch_path: "repositories/app/unstaged.patch".into(),
        untracked_tar_path: "repositories/app/untracked.tar".into(),
        conflicted_worktree_tar_path: None,
        operation_state_tar_path: None,
        linked_worktrees: Vec::new(),
    }];
    let path = restored_native_relative_path(
        HarnessKind::Claude,
        Path::new("projects/-home-me-app/session.jsonl"),
        target_primary_cwd("app", &repositories, Path::new("/workspace")).as_deref(),
    )
    .unwrap();
    assert_eq!(path, PathBuf::from("projects/-workspace-app/session.jsonl"));

    // Project memory rides along under the rewritten slug.
    let memory = restored_native_relative_path(
        HarnessKind::Claude,
        Path::new("projects/-home-me-app/memory/foo.md"),
        target_primary_cwd("app", &repositories, Path::new("/workspace")).as_deref(),
    )
    .unwrap();
    assert_eq!(
        memory,
        PathBuf::from("projects/-workspace-app/memory/foo.md")
    );
}

#[test]
fn restore_rewrites_kimi_workspace_and_state_for_target_workspace() {
    let repositories = vec![crate::archive::RepositoryManifest {
        origin_delta_pack_path: None,
        metadata: crate::archive::RepositoryMetadata {
            origin_delta: None,
            review_baseline_ref: None,
            review_refs_metadata_only: false,
            saved_refs: Default::default(),
            stash_stack: Vec::new(),
            git_operation: None,
            id: "app".into(),
            relative_destination: "app".into(),
            checkout_subdirectory: None,
            origin: "owner/app".into(),
            push_urls: Vec::new(),
            remote_workspace: false,
            plain_directory: false,
            base_commit: "a".repeat(40),
            head_commit: "a".repeat(40),
            branch: Some("main".into()),
        },
        committed_bundle_path: "repositories/app/committed.bundle".into(),
        staged_patch_path: "repositories/app/staged.patch".into(),
        unstaged_patch_path: "repositories/app/unstaged.patch".into(),
        untracked_tar_path: "repositories/app/untracked.tar".into(),
        conflicted_worktree_tar_path: None,
        operation_state_tar_path: None,
        linked_worktrees: Vec::new(),
    }];
    let path = restored_native_relative_path(
            HarnessKind::Kimi,
            Path::new(
                "sessions/wd_kimi-code_78153cfca00c/session_1b6c3192-2480-48e0-8f49-4b8a1572f5b2/state.json",
            ),
            target_primary_cwd("app", &repositories, Path::new("/workspace")).as_deref(),
        )
        .unwrap();
    assert_eq!(
        path,
        PathBuf::from(
            "sessions/wd_app_af7e243d70b1/session_1b6c3192-2480-48e0-8f49-4b8a1572f5b2/state.json",
        )
    );
    let state = restored_native_artifact_bytes(
            HarnessKind::Kimi,
            NATIVE,
            &path,
            br#"{"workDir":"/home/jonathan/Projects/kimi-code","cwd":"/home/jonathan/Projects/kimi-code"}"#,
            target_primary_cwd("app", &repositories, Path::new("/workspace")).as_deref(),
            Path::new("/profiles/imported"),
        )
        .unwrap();
    let state: Value = serde_json::from_slice(&state).unwrap();
    assert_eq!(state["workDir"], "/workspace/app");
    assert_eq!(state["cwd"], "/workspace/app");
    let registry = restored_native_artifact_bytes(
            HarnessKind::Kimi,
            NATIVE,
            Path::new("workspaces.json"),
            br#"{"version":1,"deleted_workspace_ids":[],"workspaces":{"wd_kimi-code_78153cfca00c":{"root":"/home/jonathan/Projects/kimi-code","name":"kimi-code"}}}"#,
            target_primary_cwd("app", &repositories, Path::new("/workspace")).as_deref(),
            Path::new("/profiles/imported"),
        )
        .unwrap();
    let registry: Value = serde_json::from_slice(&registry).unwrap();
    assert_eq!(
        registry["workspaces"]["wd_app_af7e243d70b1"]["root"],
        "/workspace/app"
    );
    assert!(
        registry["workspaces"]
            .get("wd_kimi-code_78153cfca00c")
            .is_none()
    );

    let index = restored_native_artifact_bytes(
            HarnessKind::Kimi,
            NATIVE,
            Path::new("session_index.jsonl"),
            br#"{"sessionId":"session_1b6c3192-2480-48e0-8f49-4b8a1572f5b2","workDir":"/home/jonathan/Projects/kimi-code","sessionDir":"/home/jonathan/.kimi-code/sessions/wd_kimi-code_78153cfca00c/session_1b6c3192-2480-48e0-8f49-4b8a1572f5b2"}"#,
            target_primary_cwd("app", &repositories, Path::new("/workspace")).as_deref(),
            Path::new("/profiles/imported"),
        )
        .unwrap();
    let index: Value = serde_json::from_slice(&index).unwrap();
    assert_eq!(index["workDir"], "/workspace/app");
    assert_eq!(
        index["sessionDir"],
        "/profiles/imported/sessions/wd_app_af7e243d70b1/session_1b6c3192-2480-48e0-8f49-4b8a1572f5b2"
    );
}

// Hard-won: #1622: Kimi ACP sessions run without workspaces.json and failed checkpoint export
#[test]
fn kimi_checkpoint_export_and_restore_succeed_without_workspaces_registry() {
    let temp = tempfile::tempdir().unwrap();
    let (mut spec, archive_path) = fixture(temp.path());
    let kimi_native = format!("session_{NATIVE}");
    spec.session.harness_kind = HarnessKind::Kimi;
    spec.session.profile_id = "kimi-1".into();
    spec.session.native_session_id = kimi_native.clone();
    spec.harness_home = temp.path().join("kimi-home");
    let source_workspace = "wd_source_1234567890ab";
    let session_dir = spec
        .harness_home
        .join("sessions")
        .join(source_workspace)
        .join(&kimi_native);
    fs::create_dir_all(session_dir.join("agents/main")).unwrap();
    fs::write(
        session_dir.join("state.json"),
        serde_json::to_vec(&json!({
            "workDir": "/source/app",
            "cwd": "/source/app",
        }))
        .unwrap(),
    )
    .unwrap();
    fs::write(session_dir.join("agents/main/wire.jsonl"), b"{}\n").unwrap();
    fs::write(
        spec.harness_home.join("session_index.jsonl"),
        format!(
            "{}\n",
            json!({
                "sessionId": kimi_native,
                "workDir": "/source/app",
                "sessionDir": session_dir,
            })
        ),
    )
    .unwrap();

    export_checkpoint(&spec).unwrap();

    let target_workspace_root = temp.path().join("restored-workspace");
    let target_cwd = target_workspace_root.join("app");
    fs::create_dir_all(&target_cwd).unwrap();
    let restored_home = temp.path().join("restored-kimi-home");
    restore_checkpoint(
        &CheckpointRestoreSpec {
            report_root: None,
            archive_path: archive_path.clone(),
            workspace_root: target_workspace_root.clone(),
            relay_root: temp.path().join("restored-relay"),
            harness_home: restored_home.clone(),
            restore_repositories: false,
            restore_native: true,
            queue_policy: QueueRestorePolicy::Restore,
            primary_repository_root: None,
        },
        &SystemGit,
    )
    .unwrap();

    assert!(!restored_home.join("workspaces.json").exists());
    let expected_state_rel = restored_native_relative_path(
        HarnessKind::Kimi,
        Path::new(&format!(
            "sessions/{source_workspace}/session_{NATIVE}/state.json"
        )),
        Some(&target_cwd),
    )
    .unwrap();
    let restored_state: Value =
        serde_json::from_slice(&fs::read(restored_home.join(&expected_state_rel)).unwrap())
            .unwrap();
    assert_eq!(
        restored_state["workDir"],
        target_cwd.to_string_lossy().as_ref()
    );
    assert_eq!(restored_state["cwd"], target_cwd.to_string_lossy().as_ref());

    let restored_index: Value =
        serde_json::from_slice(&fs::read(restored_home.join("session_index.jsonl")).unwrap())
            .unwrap();
    assert_eq!(
        restored_index["workDir"],
        target_cwd.to_string_lossy().as_ref()
    );
    assert_eq!(
        restored_index["sessionDir"],
        restored_home
            .join(expected_state_rel.parent().unwrap())
            .to_string_lossy()
            .as_ref()
    );

    // Also succeed when session_index.jsonl is absent.
    fs::remove_file(spec.harness_home.join("session_index.jsonl")).unwrap();
    let archive_without_index = temp.path().join("worker/no-index.hel.zip");
    spec.output_path = archive_without_index.clone();
    export_checkpoint(&spec).unwrap();

    let restored_home_no_index = temp.path().join("restored-kimi-home-no-index");
    restore_checkpoint(
        &CheckpointRestoreSpec {
            report_root: None,
            archive_path: archive_without_index,
            workspace_root: target_workspace_root,
            relay_root: temp.path().join("restored-relay-no-index"),
            harness_home: restored_home_no_index.clone(),
            restore_repositories: false,
            restore_native: true,
            queue_policy: QueueRestorePolicy::Restore,
            primary_repository_root: None,
        },
        &SystemGit,
    )
    .unwrap();

    assert!(!restored_home_no_index.join("workspaces.json").exists());
    assert!(!restored_home_no_index.join("session_index.jsonl").exists());
    let restored_state: Value = serde_json::from_slice(
        &fs::read(restored_home_no_index.join(&expected_state_rel)).unwrap(),
    )
    .unwrap();
    assert_eq!(
        restored_state["workDir"],
        target_cwd.to_string_lossy().as_ref()
    );
    assert_eq!(restored_state["cwd"], target_cwd.to_string_lossy().as_ref());
}

use crate::test_support::git_line as git;

fn fixture(temp: &Path) -> (CheckpointExportSpec, PathBuf) {
    let worker_root = temp.join("worker");
    fs::create_dir_all(&worker_root).unwrap();
    let harness_home = temp.join("codex");
    let native = harness_home.join("sessions/2026/08/09");
    fs::create_dir_all(&native).unwrap();
    fs::write(native.join(format!("rollout-{NATIVE}.jsonl")), b"native").unwrap();
    let workspace = temp.join("workspace");
    let repository = workspace.join("app");
    fs::create_dir_all(&repository).unwrap();
    git(&repository, &["init"]);
    git(&repository, &["config", "user.email", "hel@example.test"]);
    git(&repository, &["config", "user.name", "Hel Test"]);
    fs::write(repository.join("README.md"), b"hello").unwrap();
    git(&repository, &["add", "."]);
    git(&repository, &["commit", "-m", "base"]);
    git(
        &repository,
        &[
            "remote",
            "add",
            "origin",
            "https://github.com/example/app.git",
        ],
    );
    let base = git(&repository, &["rev-parse", "HEAD"]);
    let output = worker_root.join("source.hel.zip");
    (
        CheckpointExportSpec {
            consent: Default::default(),
            report_directories: None,
            protocol_version: CHECKPOINT_EXPORT_PROTOCOL_VERSION,
            session: SessionManifest {
                id: SESSION.into(),
                title: "test".into(),
                harness_kind: HarnessKind::Codex,
                profile_id: "codex-1".into(),
                native_session_id: NATIVE.into(),
                created_at: "2026-08-09T00:00:00Z".into(),
                checkpointed_at: "2026-08-09T00:01:00Z".into(),
                hel_version: "0.1.0".into(),
                relay_version: "0.1.0".into(),
                adapter_version: "test".into(),
            },
            target: TargetManifest {
                template_id: "local".into(),
                target_kind: "podman".into(),
                details: Default::default(),
            },
            bundle: BundleManifest {
                id: "bundle".into(),
                primary_repository: "app".into(),
            },
            relay_root: worker_root,
            harness_home,
            workspace_root: workspace,
            repositories: vec![CheckpointRepositorySpec {
                id: "app".into(),
                relative_destination: "app".into(),
                capture: CheckpointRepositoryCapture::DeltaFrom { base_commit: base },
                origin_override: None,
            }],
            canonical_session: CanonicalSessionSnapshot {
                uncertain_steering: None,
                command_ledger: None,
                assessment_state: None,
                notification_stack: None,
                native_use_evidence: None,
                pending_prompt_context: None,
                event_frontier: 1,
                event_frontier_digest: "a".repeat(64),
                session: CanonicalSessionState {
                    execution: CanonicalExecutionState::Idle,
                    last_activity_at_ms: Some(1),
                    session_title: Some("test".into()),
                    configuration: Default::default(),
                },
                transcript: vec![CanonicalTranscriptItem {
                    stable_id: "user-1".into(),
                    position: 1,
                    latest_content_event_ordinal: None,
                    created_at_ms: 1,
                    last_changed_at_ms: 1,
                    body: CanonicalTranscriptBody::User {
                        content: vec![json!({"type": "text", "text": "hello"})],
                    },
                }],
                queued_prompts: vec![CanonicalQueuedPrompt {
                    command_id: "queued-1".into(),
                    kind: CanonicalQueuedCommandKind::Prompt,
                    content: vec![json!({"type": "text", "text": "next"})],
                    queued_at_ms: 2,
                }],
                mailbox: None,
            },
            output_path: output.clone(),
        },
        output,
    )
}

/// A plain project folder is the user's own directory, not a checkout: the
/// archive says so, captures nothing about it, and a restore never touches it.
#[test]
fn a_plain_project_directory_is_recorded_but_never_captured_or_restored() {
    /// Any Git use of a plain folder is a bug, so the runner refuses to answer.
    struct NoGit;
    impl GitCommandRunner for NoGit {
        fn run(&self, _repository: &Path, command: &GitCommand) -> Result<GitOutput> {
            panic!("plain project directory ran git {command:?}");
        }
    }

    let temp = tempfile::tempdir().unwrap();
    let (mut spec, archive_path) = fixture(temp.path());
    let plain = spec.workspace_root.join("notes");
    fs::create_dir_all(plain.join("drafts")).unwrap();
    fs::write(plain.join("todo.md"), b"# todo\n").unwrap();
    fs::write(plain.join("drafts/one.md"), b"draft one\n").unwrap();
    spec.repositories = vec![CheckpointRepositorySpec {
        id: "notes".into(),
        relative_destination: "notes".into(),
        capture: CheckpointRepositoryCapture::PlainDirectory,
        origin_override: None,
    }];
    spec.bundle.primary_repository = "notes".into();
    export_checkpoint_with_git(&spec, &NoGit).unwrap();

    let archive = read_archive_verified(&archive_path).unwrap();
    let [repository] = archive.manifest.repositories.as_slice() else {
        panic!("one repository was exported");
    };
    assert!(repository.metadata.plain_directory);
    assert_eq!(
        repository.metadata.relative_destination,
        PathBuf::from("notes")
    );
    assert!(repository.metadata.head_commit.is_empty());
    assert!(repository.metadata.origin.is_empty());
    assert!(repository.metadata.saved_refs.is_empty());
    assert!(
        archive
            .manifest
            .payloads
            .iter()
            .filter(|payload| matches!(
                payload.role,
                PayloadRole::GitBundle { .. }
                    | PayloadRole::GitStagedPatch { .. }
                    | PayloadRole::GitUnstagedPatch { .. }
                    | PayloadRole::GitUntrackedTar { .. }
            ))
            .all(|payload| payload.size == 0),
        "a plain folder contributes no Git payload content"
    );

    // The same persisted repository record must survive mirror synthesis.
    let mirror = crate::mirror::Manifest {
        repositories_covered: vec![],
        primary_repository: None,
        files: vec![],
        worker_fields_ordinal: 0,
        trigger: "test".into(),
        git: mj_core::relay::GitCapture::Captured,
        git_ordinal: None,
        git_ordinals: Default::default(),
        retained_checkouts: Default::default(),
        git_capture_times: Some(Default::default()),
        history_only: false,
        git_notices: vec![],
    };
    let synthesized = crate::mirror::synthesize_mirror_archive(
        temp.path(),
        &mirror,
        spec.canonical_session.clone(),
        spec.session.clone(),
        spec.target.clone(),
        spec.bundle.clone(),
        vec![repository.metadata.clone()],
        None,
        temp.path(),
    )
    .unwrap();
    let synthesized_archive = read_archive_verified(&synthesized.path).unwrap();
    assert_eq!(
        synthesized_archive.manifest.repositories[0].metadata,
        repository.metadata
    );
    restore_checkpoint(
        &CheckpointRestoreSpec {
            archive_path: synthesized.path.clone(),
            workspace_root: spec.workspace_root.clone(),
            report_root: None,
            relay_root: temp.path().join("mirror-relay"),
            harness_home: temp.path().join("mirror-home"),
            restore_repositories: true,
            restore_native: true,
            queue_policy: QueueRestorePolicy::Restore,
            primary_repository_root: Some(plain.clone()),
        },
        &NoGit,
    )
    .unwrap();

    // The user keeps working in the folder, and a restore must leave it alone:
    // no checkout, no overwrite, no removal of anything added since.
    fs::write(plain.join("todo.md"), b"# todo\n\nnew work\n").unwrap();
    fs::write(plain.join("later.md"), b"written later\n").unwrap();
    let restore_root = temp.path().join("restore-workspace");
    fs::create_dir_all(restore_root.join("notes")).unwrap();
    fs::copy(plain.join("todo.md"), restore_root.join("notes/todo.md")).unwrap();
    restore_repositories(&archive_path, &restore_root, &NoGit).unwrap();
    assert_eq!(
        fs::read_to_string(restore_root.join("notes/todo.md")).unwrap(),
        "# todo\n\nnew work\n"
    );
    assert!(!restore_root.join("notes/drafts").exists());
}

// Hard-won: 7d68f8bde: the staged copy must own its size when the live source changes at EOF.
#[test]
fn staged_checkpoint_preserves_export_contents_and_defers_canonical_history() {
    let temp = tempfile::tempdir().unwrap();
    let (export_spec, legacy_path) = fixture(temp.path());
    let large_native = export_spec
        .harness_home
        .join(format!("sessions/2026/08/09/rollout-{NATIVE}.jsonl"));
    fs::write(&large_native, vec![b'n'; 128 * 1024]).unwrap();
    // The same stream used by capture can reach EOF just before the harness
    // appends. Its result must describe the sealed destination, not the source.
    struct AppendAtEof {
        source: File,
        path: PathBuf,
        appended: bool,
    }
    impl Read for AppendAtEof {
        fn read(&mut self, bytes: &mut [u8]) -> std::io::Result<usize> {
            let count = self.source.read(bytes)?;
            if count == 0 && !self.appended {
                self.appended = true;
                fs::OpenOptions::new()
                    .append(true)
                    .open(&self.path)?
                    .write_all(b"later harness bytes")?;
            }
            Ok(count)
        }
    }
    let copied = write_private_reader(
        temp.path(),
        Path::new("owned-native-copy"),
        &mut AppendAtEof {
            source: File::open(&large_native).unwrap(),
            path: large_native.clone(),
            appended: false,
        },
        0o600,
    )
    .unwrap();
    assert_eq!(
        copied,
        fs::metadata(temp.path().join("owned-native-copy"))
            .unwrap()
            .len()
    );
    assert!(fs::metadata(&large_native).unwrap().len() > copied);
    struct AppendDuringGit {
        path: PathBuf,
        appended: std::sync::atomic::AtomicBool,
    }
    impl GitCommandRunner for AppendDuringGit {
        fn run(&self, repository: &Path, command: &GitCommand) -> Result<GitOutput> {
            if !self
                .appended
                .swap(true, std::sync::atomic::Ordering::SeqCst)
            {
                fs::OpenOptions::new()
                    .append(true)
                    .open(&self.path)?
                    .write_all(b"async native write during Git")?;
            }
            SystemGit.run(repository, command)
        }
    }
    let captured = fs::read(&large_native).unwrap();
    export_checkpoint_with_git(
        &export_spec,
        &AppendDuringGit {
            path: large_native.clone(),
            appended: std::sync::atomic::AtomicBool::new(false),
        },
    )
    .unwrap();
    let legacy = read_archive_verified(&export_spec.output_path).unwrap();
    let native = legacy
        .manifest
        .payloads
        .iter()
        .find(|payload| matches!(payload.role, PayloadRole::NativeArtifact { .. }))
        .unwrap();
    assert_eq!(legacy.payload(native).unwrap(), captured);
    assert!(fs::metadata(&large_native).unwrap().len() > captured.len() as u64);
    fs::write(&large_native, captured).unwrap();

    let reports = export_spec
        .workspace_root
        .join(mj_core::subagent::REPORT_ROOT_DIR)
        .join("large-child");
    fs::create_dir_all(&reports).unwrap();
    File::create(reports.join("build-artifact"))
        .unwrap()
        .set_len(mj_core::subagent::MAX_CHECKPOINT_REPORT_BYTES + 1)
        .unwrap();

    let stage_path = export_spec.relay_root.join("checkpoint-stage-test");
    let capture_spec = CheckpointCaptureSpec {
        report_directories: None,
        protocol_version: CHECKPOINT_STAGING_PROTOCOL_VERSION,
        session: export_spec.session.clone(),
        target: export_spec.target.clone(),
        bundle: export_spec.bundle.clone(),
        relay_root: export_spec.relay_root.clone(),
        harness_home: export_spec.harness_home.clone(),
        workspace_root: export_spec.workspace_root.clone(),
        repositories: export_spec.repositories.clone(),
        allow_empty_native: false,
        stage_path: stage_path.clone(),
        refresh_existing: false,
    };
    let capture_json = serde_json::to_vec(&capture_spec).unwrap();
    assert!(
        !String::from_utf8_lossy(&capture_json).contains("queued-1"),
        "canonical history crossed the barrier in the capture request"
    );
    let captured = capture_checkpoint(&capture_spec, &SystemGit).unwrap();
    assert!(!captured.reused_native);
    assert_eq!(captured.omitted_reports.files, 1);
    assert_eq!(
        captured.omitted_reports.bytes,
        mj_core::subagent::MAX_CHECKPOINT_REPORT_BYTES + 1
    );
    assert!(captured.native_bytes >= 128 * 1024);
    assert!(stage_path.join(CHECKPOINT_STAGE_MANIFEST).is_file());
    let native_stage = stage_path.join("native/00000000");
    let native_stage_modified = fs::metadata(&native_stage).unwrap().modified().unwrap();
    let mut refresh_spec = capture_spec.clone();
    refresh_spec.refresh_existing = true;
    let refreshed = capture_checkpoint(&refresh_spec, &SystemGit).unwrap();
    assert!(refreshed.reused_native);
    assert_eq!(refreshed.omitted_reports, captured.omitted_reports);
    assert_eq!(refreshed.native_bytes, captured.native_bytes);
    assert_eq!(
        fs::metadata(&native_stage).unwrap().modified().unwrap(),
        native_stage_modified,
        "barrier catch-up rewrote unchanged native history"
    );

    let staged_path = export_spec.relay_root.join("staged.hel.zip");
    let pack_spec = CheckpointPackSpec {
        protocol_version: CHECKPOINT_STAGING_PROTOCOL_VERSION,
        relay_root: export_spec.relay_root.clone(),
        stage_path: stage_path.clone(),
        canonical_session: export_spec.canonical_session.clone(),
        output_path: staged_path.clone(),
    };
    let packed = pack_checkpoint(&pack_spec).unwrap();
    assert_eq!(
        packed.event_frontier,
        export_spec.canonical_session.event_frontier
    );
    assert!(!stage_path.exists(), "consumed stage was not removed");

    let legacy = read_archive_verified(&legacy_path).unwrap();
    let staged = read_archive_verified(&staged_path).unwrap();
    assert_eq!(staged.manifest, legacy.manifest);
    assert_eq!(staged.payloads, legacy.payloads);
}

#[test]
fn legacy_checkpoint_streams_large_repository_and_linked_worktree_payloads() {
    use crate::archive::{RepositoryPayload, StagedPayload, write_archive_atomic_with_payloads};

    let temp = tempfile::tempdir().unwrap();
    let (spec, _) = fixture(temp.path());
    let repository = spec.workspace_root.join("app");
    let origin = temp.path().join("origin.git");
    git(
        &repository,
        &["clone", "--bare", ".", origin.to_str().unwrap()],
    );
    git(
        &repository,
        &["remote", "set-url", "origin", origin.to_str().unwrap()],
    );

    // Incompressible binary data keeps both the bundle and binary patch
    // streams larger than a pipe buffer, including after Git compresses them.
    const SIZE: usize = 2 * 1024 * 1024;
    let mut seed = 1588_u64;
    let mut data = || {
        (0..SIZE)
            .map(|_| {
                seed ^= seed << 13;
                seed ^= seed >> 7;
                seed ^= seed << 17;
                seed as u8
            })
            .collect::<Vec<_>>()
    };
    let committed = data();
    fs::write(repository.join("binary"), &committed).unwrap();
    git(&repository, &["add", "binary"]);
    git(&repository, &["commit", "-m", "binary history"]);

    let linked = repository.join("linked");
    git(&repository, &["worktree", "add", "--detach", "linked"]);
    let mut dirty = Vec::new();
    for worktree in [&repository, &linked] {
        let staged = data();
        let unstaged = data();
        let untracked = data();
        fs::write(worktree.join("binary"), &staged).unwrap();
        git(worktree, &["add", "binary"]);
        fs::write(worktree.join("binary"), &unstaged).unwrap();
        fs::write(worktree.join("untracked"), &untracked).unwrap();
        dirty.push((staged, unstaged, untracked));
    }

    let stage_path = spec.relay_root.join("checkpoint-stage-stream");
    let captured = capture_checkpoint(
        &CheckpointCaptureSpec {
            protocol_version: CHECKPOINT_STAGING_PROTOCOL_VERSION,
            session: spec.session.clone(),
            target: spec.target.clone(),
            bundle: spec.bundle.clone(),
            relay_root: spec.relay_root.clone(),
            harness_home: spec.harness_home.clone(),
            workspace_root: spec.workspace_root.clone(),
            repositories: spec.repositories.clone(),
            report_directories: None,
            allow_empty_native: false,
            stage_path: stage_path.clone(),
            refresh_existing: false,
        },
        &SystemGit,
    )
    .unwrap();
    let staged_manifest: CheckpointStageManifest =
        serde_json::from_reader(File::open(stage_path.join(CHECKPOINT_STAGE_MANIFEST)).unwrap())
            .unwrap();
    let repositories =
        read_sealed_checkpoint_repositories(&stage_path, staged_manifest.repositories).unwrap();
    let snapshot = &repositories[0];
    let worktree = &snapshot.linked_worktrees[0];
    let payload_bytes: u64 = [
        &snapshot.committed_bundle,
        &snapshot.staged_patch,
        &snapshot.unstaged_patch,
        &snapshot.untracked_tar,
        &worktree.staged_patch,
        &worktree.unstaged_patch,
        &worktree.untracked_tar,
    ]
    .into_iter()
    .map(|payload| {
        let StagedPayload::File(path) = payload else {
            panic!("repository payload was buffered in memory");
        };
        assert!(path.starts_with(&stage_path));
        let size = payload.size().unwrap();
        assert!(
            size >= SIZE as u64,
            "{} contains only {size} bytes",
            path.display()
        );
        size
    })
    .sum();
    assert_eq!(captured.repository_bytes, payload_bytes);

    let atomic_path = spec.relay_root.join("atomic.hel.zip");
    let atomic = write_archive_atomic_with_payloads(
        &atomic_path,
        &ArchiveInput {
            session: staged_manifest.session,
            target: staged_manifest.target,
            bundle: staged_manifest.bundle,
            canonical_session: spec.canonical_session.clone(),
            native_artifacts: staged_manifest
                .native_artifacts
                .into_iter()
                .map(|artifact| NativeArtifact {
                    relative_path: artifact.relative_path,
                    data: mj_core::archive::NativeArtifactData::File(
                        stage_path.join(artifact.body_path),
                    ),
                    mode: artifact.mode,
                })
                .collect(),
            repositories,
        },
    )
    .unwrap();
    pack_checkpoint(&CheckpointPackSpec {
        protocol_version: CHECKPOINT_STAGING_PROTOCOL_VERSION,
        relay_root: spec.relay_root.clone(),
        stage_path: stage_path.clone(),
        canonical_session: spec.canonical_session,
        output_path: spec.output_path.clone(),
    })
    .unwrap();
    assert!(!stage_path.exists());
    let verified = verify_archive_streaming(&spec.output_path).unwrap();
    assert_eq!(verified.manifest, atomic.manifest);

    let restored_root = temp.path().join("restored");
    fs::create_dir(&restored_root).unwrap();
    git(&restored_root, &["clone", origin.to_str().unwrap(), "app"]);
    restore_checkpoint(
        &CheckpointRestoreSpec {
            report_root: None,
            archive_path: spec.output_path,
            workspace_root: restored_root.clone(),
            relay_root: temp.path().join("restored-relay"),
            harness_home: temp.path().join("restored-home"),
            restore_repositories: true,
            restore_native: false,
            queue_policy: QueueRestorePolicy::Discard,
            primary_repository_root: None,
        },
        &SystemGit,
    )
    .unwrap();
    for (worktree, (staged, unstaged, untracked)) in ["app", "app/linked"].into_iter().zip(dirty) {
        let path = restored_root.join(worktree);
        let read_git = |revision: &str| {
            let output = SystemGit
                .run(
                    &path,
                    &GitCommand {
                        arguments: vec!["show".into(), revision.into()],
                        ..Default::default()
                    },
                )
                .unwrap();
            assert_eq!(output.status, 0);
            output.stdout
        };
        assert!(
            read_git("HEAD:binary") == committed,
            "{worktree} commit changed"
        );
        assert!(read_git(":binary") == staged, "{worktree} index changed");
        assert!(
            fs::read(path.join("binary")).unwrap() == unstaged,
            "{worktree} edit changed"
        );
        assert!(
            fs::read(path.join("untracked")).unwrap() == untracked,
            "{worktree} untracked file changed"
        );
    }
}

#[test]
fn prestage_catch_up_recaptures_native_history_that_changed_before_the_barrier() {
    let temp = tempfile::tempdir().unwrap();
    let (export_spec, _) = fixture(temp.path());
    let stage_path = export_spec.relay_root.join("checkpoint-stage-test");
    let mut capture_spec = CheckpointCaptureSpec {
        report_directories: None,
        protocol_version: CHECKPOINT_STAGING_PROTOCOL_VERSION,
        session: export_spec.session,
        target: export_spec.target,
        bundle: export_spec.bundle,
        relay_root: export_spec.relay_root,
        harness_home: export_spec.harness_home,
        workspace_root: export_spec.workspace_root,
        repositories: export_spec.repositories,
        allow_empty_native: false,
        stage_path,
        refresh_existing: false,
    };
    let first = capture_checkpoint(&capture_spec, &SystemGit).unwrap();
    assert!(!first.reused_native);
    let rollout = capture_spec
        .harness_home
        .join(format!("sessions/2026/08/09/rollout-{NATIVE}.jsonl"));
    fs::write(&rollout, b"native changed before barrier").unwrap();

    capture_spec.refresh_existing = true;
    let refreshed = capture_checkpoint(&capture_spec, &SystemGit).unwrap();
    assert!(!refreshed.reused_native);
    assert!(refreshed.native_bytes > first.native_bytes);
}

#[test]
#[ignore = "timing measurement against MJ_CHECKPOINT_BENCH_ARCHIVE"]
fn checkpoint_packaging_throughput() {
    let source = std::env::var_os("MJ_CHECKPOINT_BENCH_ARCHIVE")
        .map(PathBuf::from)
        .expect("set MJ_CHECKPOINT_BENCH_ARCHIVE");
    let read_started = std::time::Instant::now();
    let archive = read_archive_verified(&source).unwrap();
    let canonical_session = archive.canonical_session().unwrap();
    let native_artifacts = archive
        .manifest
        .payloads
        .iter()
        .filter_map(|descriptor| {
            let PayloadRole::NativeArtifact { relative_path } = &descriptor.role else {
                return None;
            };
            Some(NativeArtifact {
                relative_path: relative_path.clone(),
                data: (archive.payload(descriptor).unwrap().to_vec()).into(),
                mode: descriptor.mode,
            })
        })
        .collect::<Vec<_>>();
    let repositories = archive
        .manifest
        .repositories
        .iter()
        .map(|repository| archived_repository_snapshot(&archive, repository).unwrap())
        .collect::<Vec<_>>();
    let payload_bytes = native_artifacts
        .iter()
        .map(|artifact| artifact.size().unwrap())
        .chain(repositories.iter().flat_map(|repository| {
            [
                repository.committed_bundle.len() as u64,
                repository.staged_patch.len() as u64,
                repository.unstaged_patch.len() as u64,
                repository.untracked_tar.len() as u64,
            ]
        }))
        .sum::<u64>()
        + serde_json::to_vec(&canonical_session).unwrap().len() as u64;
    let read_elapsed = read_started.elapsed();
    let stage_fixture = tempfile::tempdir().unwrap();
    let relay_root = stage_fixture.path().join("worker");
    let harness_home = stage_fixture.path().join("harness");
    let workspace_root = stage_fixture.path().join("workspace");
    let repository_root = workspace_root.join("app");
    fs::create_dir_all(&relay_root).unwrap();
    fs::create_dir_all(&harness_home).unwrap();
    fs::create_dir_all(&repository_root).unwrap();
    for artifact in &native_artifacts {
        write_private_file(
            &harness_home,
            &artifact.relative_path,
            &artifact.data.bytes().unwrap(),
            artifact.mode,
        )
        .unwrap();
    }
    git(&repository_root, &["init"]);
    git(
        &repository_root,
        &["config", "user.email", "hel@example.test"],
    );
    git(&repository_root, &["config", "user.name", "Hel Test"]);
    fs::write(repository_root.join("README.md"), b"benchmark").unwrap();
    git(&repository_root, &["add", "."]);
    git(&repository_root, &["commit", "-m", "benchmark"]);
    let capture_spec = CheckpointCaptureSpec {
        report_directories: None,
        protocol_version: CHECKPOINT_STAGING_PROTOCOL_VERSION,
        session: archive.manifest.session.clone(),
        target: archive.manifest.target.clone(),
        bundle: archive.manifest.bundle.clone(),
        relay_root,
        harness_home,
        workspace_root,
        repositories: vec![CheckpointRepositorySpec {
            id: "app".into(),
            relative_destination: "app".into(),
            capture: CheckpointRepositoryCapture::MetadataOnly,
            origin_override: None,
        }],
        allow_empty_native: false,
        stage_path: stage_fixture.path().join("worker/checkpoint-stage"),
        refresh_existing: false,
    };
    let prestage_started = std::time::Instant::now();
    capture_checkpoint(&capture_spec, &SystemGit).unwrap();
    let prestage_elapsed = prestage_started.elapsed();
    let catch_up_started = std::time::Instant::now();
    capture_checkpoint(
        &CheckpointCaptureSpec {
            report_directories: None,
            refresh_existing: true,
            ..capture_spec
        },
        &SystemGit,
    )
    .unwrap();
    let catch_up_elapsed = catch_up_started.elapsed();
    let output_directory = tempfile::tempdir().unwrap();
    let output = output_directory.path().join("benchmark.hel.zip");
    let pack_started = std::time::Instant::now();
    write_archive_hashed(
        &output,
        &ArchiveInput {
            session: archive.manifest.session,
            target: archive.manifest.target,
            bundle: archive.manifest.bundle,
            canonical_session,
            native_artifacts,
            repositories,
        },
    )
    .unwrap();
    eprintln!(
        "checkpoint benchmark: payload_bytes={payload_bytes} read_ms={} prestage_ms={} catch_up_ms={} pack_ms={}",
        read_elapsed.as_millis(),
        prestage_elapsed.as_millis(),
        catch_up_elapsed.as_millis(),
        pack_started.elapsed().as_millis()
    );
}

#[test]
#[ignore = "timing measurement against a real Codex archive and harness home"]
fn codex_root_archive_throughput() {
    const BASELINE_MS: u128 = 46_124;
    let source = std::env::var_os("MJ_CHECKPOINT_BENCH_ARCHIVE")
        .map(PathBuf::from)
        .expect("set MJ_CHECKPOINT_BENCH_ARCHIVE");
    let harness_home = std::env::var_os("MJ_CHECKPOINT_BENCH_HARNESS_HOME")
        .map(PathBuf::from)
        .expect("set MJ_CHECKPOINT_BENCH_HARNESS_HOME");
    let metadata = verify_archive_streaming(&source).unwrap();
    assert_eq!(metadata.manifest.session.harness_kind, HarnessKind::Codex);
    assert!(
        metadata.manifest.payloads.iter().all(|payload| {
            !matches!(
                &payload.role,
                PayloadRole::GitBundle { .. }
                    | PayloadRole::GitStagedPatch { .. }
                    | PayloadRole::GitUnstagedPatch { .. }
                    | PayloadRole::GitUntrackedTar { .. }
            ) || payload.size == 0
        }),
        "benchmark source must use metadata-only repository capture"
    );

    // Prime the persistent negative verdicts exactly as a prior checkpoint
    // does. The timed run models the repeat-checkpoint path.
    let native_session_id = &metadata.manifest.session.native_session_id;
    let mut scan_cache = CodexScanCache::empty(native_session_id);
    let warm = collect_native_artifacts_cached(
        HarnessKind::Codex,
        &harness_home,
        native_session_id,
        false,
        Some(&mut scan_cache),
    )
    .unwrap();
    assert_eq!(
        warm.len(),
        1,
        "benchmark must capture only the root rollout"
    );
    drop(warm);

    let output_directory = tempfile::tempdir_in(source.parent().unwrap()).unwrap();
    let output = output_directory.path().join("export.hel.zip");
    let installed = output_directory.path().join("installed.hel.zip");
    let started = std::time::Instant::now();
    let collect_started = std::time::Instant::now();
    let native_artifacts = collect_native_artifacts_cached(
        HarnessKind::Codex,
        &harness_home,
        native_session_id,
        false,
        Some(&mut scan_cache),
    )
    .unwrap();
    let native_bytes = native_artifacts
        .iter()
        .map(|artifact| artifact.size().unwrap())
        .sum::<u64>();
    let collect_ms = collect_started.elapsed().as_millis();
    let repositories = metadata
        .manifest
        .repositories
        .iter()
        .map(|repository| RepositorySnapshot {
            origin_delta_pack: None,
            metadata: repository.metadata.clone(),
            committed_bundle: Vec::new(),
            staged_patch: Vec::new(),
            unstaged_patch: Vec::new(),
            untracked_tar: Vec::new(),
            operation_payloads: None,
            linked_worktrees: Vec::new(),
        })
        .collect::<Vec<_>>();
    let archive_started = std::time::Instant::now();
    let sha256 = write_archive_hashed_borrowed(
        &output,
        &metadata.manifest.session,
        &metadata.manifest.target,
        &metadata.manifest.bundle,
        &metadata.canonical_session,
        &native_artifacts,
        &repositories,
    )
    .unwrap();
    let archive_ms = archive_started.elapsed().as_millis();
    let copy_started = std::time::Instant::now();
    fs::copy(&output, &installed).unwrap();
    let copy_ms = copy_started.elapsed().as_millis();
    let checksum_started = std::time::Instant::now();
    let installed_sha256 = checkpoint_sha256(&installed).unwrap();
    let checksum_ms = checksum_started.elapsed().as_millis();
    let total_ms = started.elapsed().as_millis();
    assert_eq!(installed_sha256, sha256);
    eprintln!(
        "Codex root archive benchmark: native_bytes={native_bytes} archive_bytes={} collect_ms={collect_ms} archive_ms={archive_ms} copy_ms={copy_ms} checksum_ms={checksum_ms} total_ms={total_ms} target_ms={}",
        fs::metadata(&installed).unwrap().len(),
        BASELINE_MS / 10
    );
    assert!(
        total_ms <= BASELINE_MS / 10,
        "root-only repeat export took {total_ms}ms; 10x target is {}ms",
        BASELINE_MS / 10
    );
}

#[test]
fn checkpoint_collects_the_configured_memory_replica_for_non_claude_harnesses() {
    let temp = tempfile::tempdir().unwrap();
    let (mut spec, _) = fixture(temp.path());
    let memory_root = spec.harness_home.join("projects/replica/memory");
    fs::create_dir_all(&memory_root).unwrap();
    fs::write(memory_root.join("MEMORY.md"), "remember this").unwrap();
    let baseline = spec
        .harness_home
        .join("projects/replica/.hel-memory-baseline");
    fs::create_dir_all(baseline.join("nested")).unwrap();
    let baseline_body = "baseline before unsynced edit\n".repeat(4096);
    fs::write(baseline.join("nested/note.md"), &baseline_body).unwrap();
    let record = r#"{"base":{"files":{}},"base_version":null,"handout":null,"incoming":null}"#;
    fs::write(baseline.join(".hel-memory-record.json"), record).unwrap();
    mj_core::worker_launch::WorkerLaunchConfig {
        parked_move: None,
        accepted_reload_operation_id: None,
        cpu_accounting: Default::default(),
        no_github_credentials: false,
        github_subscribe: false,
        oracle: false,
        orchestrator: false,
        orchestrators_enabled: false,
        initial_commands: Vec::new(),
        reviewer_launch: None,
        mcp_servers: Vec::new(),
        goal_resume_request: Default::default(),
        target_environment: Default::default(),
        seed_image_environment: false,
        run_mode: Default::default(),
        suspend_capture: None,
        review_capture: false,
        review_trigger: Default::default(),
        session_id: SESSION.into(),
        harness: HarnessKind::Codex,
        harness_home: spec.harness_home.clone(),
        authentication_marker: None,
        bridge_command: "codex-acp".into(),
        bridge_args: Vec::new(),
        harness_runtime: mj_core::worker_launch::HarnessRuntimePolicy::Ambient,
        environment: Default::default(),
        excluded_environment: Vec::new(),
        cwd: spec.workspace_root.join("app"),
        additional_directories: Vec::new(),
        writable_directories: Vec::new(),
        native_session_id: Some(NATIVE.into()),
        subagents: mj_core::subagent::SubagentPolicy::Native,
        handback_tool: false,
        subagent_kind: None,
        agent_mailboxes_enabled: true,
        subtle_subagents: true,
        initial_model: None,
        project_memory: Some(mj_core::worker_launch::ProjectMemoryLaunchConfig {
            history_socket: None,
            project_key: "project".into(),
            root: memory_root,
            baseline_root: spec
                .harness_home
                .join("projects/replica/.hel-memory-baseline"),
            repository_roots: Default::default(),
            mcp_delivery: mj_core::worker_launch::ProjectMemoryMcpDelivery::Acp,
        }),
        execution_policy: mj_core::config::ExecutionPolicy::Unconstrained,
        claude_permission_mode: Default::default(),
        mjolnir_guardian: true,
        observe_policy: None,
    }
    .write(&spec.relay_root.join("launch.json"))
    .unwrap();

    let artifacts = collect_checkpoint_native_artifacts(
        &spec.session,
        &spec.relay_root,
        &spec.harness_home,
        &spec.workspace_root,
        None,
        false,
        &NoNativeCheckpointState,
    )
    .unwrap();
    assert!(artifacts.iter().any(|artifact| {
        artifact.relative_path == Path::new("projects/replica/memory/MEMORY.md")
            && artifact_bytes(artifact) == b"remember this"
    }));
    export_checkpoint(&spec).unwrap();
    let restored = temp.path().join("restored-home");
    restore_checkpoint(
        &CheckpointRestoreSpec {
            report_root: None,
            archive_path: spec.output_path.clone(),
            workspace_root: spec.workspace_root.clone(),
            relay_root: temp.path().join("restored-relay"),
            harness_home: restored.clone(),
            restore_repositories: false,
            restore_native: true,
            queue_policy: QueueRestorePolicy::Restore,
            primary_repository_root: None,
        },
        &SystemGit,
    )
    .unwrap();
    assert_eq!(
        fs::read_to_string(restored.join("projects/replica/.hel-memory-baseline/nested/note.md"))
            .unwrap(),
        baseline_body
    );
    assert_eq!(
        fs::read_to_string(restored.join("projects/replica/memory/MEMORY.md")).unwrap(),
        "remember this"
    );
    // A cross-harness resume discards native history, but memory still belongs
    // to the session and must come from the archived replica and baseline.
    let cross_home = temp.path().join("cross-harness-home");
    let cross_relay = temp.path().join("cross-harness-relay");
    fs::create_dir_all(&cross_relay).unwrap();
    let mut launch =
        mj_core::worker_launch::WorkerLaunchConfig::read(&spec.relay_root.join("launch.json"))
            .unwrap();
    let memory = launch.project_memory.as_mut().unwrap();
    memory.root = cross_home.join("projects/replica/memory");
    memory.baseline_root = cross_home.join("projects/replica/.hel-memory-baseline");
    launch.write(&cross_relay.join("launch.json")).unwrap();
    restore_checkpoint(
        &CheckpointRestoreSpec {
            report_root: None,
            archive_path: spec.output_path.clone(),
            workspace_root: spec.workspace_root.clone(),
            relay_root: cross_relay,
            harness_home: cross_home.clone(),
            restore_repositories: false,
            restore_native: false,
            queue_policy: QueueRestorePolicy::Restore,
            primary_repository_root: None,
        },
        &SystemGit,
    )
    .unwrap();
    assert_eq!(
        fs::read_to_string(cross_home.join("projects/replica/memory/MEMORY.md")).unwrap(),
        "remember this"
    );
    assert_eq!(
        fs::read_to_string(cross_home.join("projects/replica/.hel-memory-baseline/nested/note.md"))
            .unwrap(),
        baseline_body
    );
    assert_eq!(
        fs::read_to_string(
            cross_home.join("projects/replica/.hel-memory-baseline/.hel-memory-record.json")
        )
        .unwrap(),
        record
    );

    // Claude remaps project directories for native history. The private memory
    // slug must remain stable instead of being remapped to the workspace slug.
    spec.session.harness_kind = HarnessKind::Claude;
    let transcript = spec
        .harness_home
        .join(format!("projects/old/{NATIVE}.jsonl"));
    fs::create_dir_all(transcript.parent().unwrap()).unwrap();
    fs::write(transcript, "transcript").unwrap();
    spec.output_path = spec.relay_root.join("claude-memory.zip");
    export_checkpoint(&spec).unwrap();
    let claude_home = temp.path().join("claude-restored-home");
    let claude_relay = temp.path().join("claude-restored-relay");
    fs::create_dir_all(&claude_relay).unwrap();
    let mut launch =
        mj_core::worker_launch::WorkerLaunchConfig::read(&spec.relay_root.join("launch.json"))
            .unwrap();
    let memory = launch.project_memory.as_mut().unwrap();
    memory.root = claude_home.join("projects/replica/memory");
    memory.baseline_root = claude_home.join("projects/replica/.hel-memory-baseline");
    launch.write(&claude_relay.join("launch.json")).unwrap();
    restore_checkpoint(
        &CheckpointRestoreSpec {
            report_root: None,
            archive_path: spec.output_path.clone(),
            workspace_root: spec.workspace_root.clone(),
            relay_root: claude_relay,
            harness_home: claude_home.clone(),
            restore_repositories: false,
            restore_native: true,
            queue_policy: QueueRestorePolicy::Restore,
            primary_repository_root: None,
        },
        &SystemGit,
    )
    .unwrap();
    assert_eq!(
        fs::read_to_string(claude_home.join("projects/replica/memory/MEMORY.md")).unwrap(),
        "remember this"
    );
    assert_eq!(
        fs::read_to_string(
            claude_home.join("projects/replica/.hel-memory-baseline/nested/note.md")
        )
        .unwrap(),
        baseline_body
    );
    spec.session.harness_kind = HarnessKind::Codex;

    // The archive has only file entries. Empty roots must survive as roots,
    // including an empty replica that represents a deletion of the last note.
    for empty_replica in [true, false] {
        let replica = spec.harness_home.join("projects/replica/memory");
        for root in [&replica, &baseline] {
            fs::remove_dir_all(root).unwrap();
            fs::create_dir_all(root).unwrap();
        }
        let nonempty = if empty_replica { &baseline } else { &replica };
        fs::write(nonempty.join("note.md"), &baseline_body).unwrap();
        spec.output_path = spec.relay_root.join(format!("empty-{empty_replica}.zip"));
        export_checkpoint(&spec).unwrap();
        let home = temp.path().join(format!("restored-{empty_replica}"));
        restore_checkpoint(
            &CheckpointRestoreSpec {
                report_root: None,
                archive_path: spec.output_path.clone(),
                workspace_root: spec.workspace_root.clone(),
                relay_root: temp.path().join(format!("relay-{empty_replica}")),
                harness_home: home.clone(),
                restore_repositories: false,
                restore_native: true,
                queue_policy: QueueRestorePolicy::Restore,
                primary_repository_root: None,
            },
            &SystemGit,
        )
        .unwrap();
        let restored_replica = home.join("projects/replica/memory");
        let restored_baseline = home.join("projects/replica/.hel-memory-baseline");
        assert!(restored_replica.is_dir());
        assert!(restored_baseline.is_dir());
        let replica_tree = mj_core::project_memory::ProjectMemoryStore::new(restored_replica)
            .snapshot()
            .unwrap();
        let baseline_tree = mj_core::project_memory::ProjectMemoryStore::new(restored_baseline)
            .snapshot()
            .unwrap();
        assert_eq!(replica_tree.is_empty(), empty_replica);
        assert_eq!(baseline_tree.is_empty(), !empty_replica);
    }
}

#[test]
fn checkpoint_collects_memory_from_a_legacy_worker_launch_config() {
    let temp = tempfile::tempdir().unwrap();
    let (spec, _) = fixture(temp.path());
    let memory_root = spec.harness_home.join("projects/replica/memory");
    fs::create_dir_all(&memory_root).unwrap();
    fs::write(memory_root.join("MEMORY.md"), "legacy memory").unwrap();
    let legacy_launch = json!({
        "session_id": SESSION,
        "harness": "codex",
        "bridge_command": "codex-acp",
        "bridge_args": [],
        "environment": {},
        "cwd": spec.workspace_root.join("app"),
        "native_session_id": NATIVE,
        "project_memory": {
            "project_key": "project",
            "root": memory_root,
            "baseline_root": spec.harness_home.join("projects/replica/.hel-memory-baseline"),
            "repository_roots": {}
        },
        "force_unrestricted_mode": true
    });
    fs::write(
        spec.relay_root.join("launch.json"),
        serde_json::to_vec_pretty(&legacy_launch).unwrap(),
    )
    .unwrap();

    let artifacts = collect_checkpoint_native_artifacts(
        &spec.session,
        &spec.relay_root,
        &spec.harness_home,
        &spec.workspace_root,
        None,
        false,
        &NoNativeCheckpointState,
    )
    .unwrap();

    assert!(artifacts.iter().any(|artifact| {
        artifact.relative_path == Path::new("projects/replica/memory/MEMORY.md")
            && artifact_bytes(artifact) == b"legacy memory"
    }));
}

#[test]
fn project_memory_replica_accepts_an_ssh_home_relative_path() {
    let relative = Path::new(".local/share/hel/profiles/session/projects/replica/memory");
    let home = PathBuf::from(std::env::var_os("HOME").expect("test HOME is missing"));

    assert_eq!(
        resolve_home_relative_target_path(relative).unwrap(),
        home.join(relative)
    );
    assert!(resolve_home_relative_target_path(Path::new("../memory")).is_err());
}

#[cfg(unix)]
#[test]
fn checkpoints_collect_memory_through_a_legacy_worker_profile_link() {
    for states_home in [true, false] {
        let temp = tempfile::tempdir().unwrap();
        let (mut spec, _) = fixture(temp.path());
        let installed_home = spec.harness_home.clone();
        let memory = installed_home.join("projects/legacy/memory");
        fs::create_dir_all(&memory).unwrap();
        let body = "legacy memory survives upgrade\n".repeat(4096);
        assert!(body.len() > 64 * 1024);
        fs::write(memory.join("MEMORY.md"), &body).unwrap();
        let mut launch = json!({
            "harness": "codex",
            "environment": { "CODEX_HOME": installed_home },
            "project_memory": { "root": memory },
            "force_unrestricted_mode": true
        });
        if states_home {
            launch["harness_home"] = json!(installed_home);
        }
        fs::write(
            spec.relay_root.join("launch.json"),
            serde_json::to_vec(&launch).unwrap(),
        )
        .unwrap();
        spec.harness_home = spec.relay_root.join("profile");
        std::os::unix::fs::symlink(&installed_home, &spec.harness_home).unwrap();

        export_checkpoint(&spec).unwrap();
        let legacy = read_archive_verified(&spec.output_path).unwrap();
        assert!(legacy.manifest.payloads.iter().any(|descriptor| {
            matches!(&descriptor.role, PayloadRole::NativeArtifact { relative_path }
                if relative_path == Path::new("projects/legacy/memory/MEMORY.md"))
                && legacy.payload(descriptor).unwrap() == body.as_bytes()
        }));

        let stage_path = spec.relay_root.join("checkpoint-stage");
        capture_checkpoint(
            &CheckpointCaptureSpec {
                report_directories: None,
                protocol_version: CHECKPOINT_STAGING_PROTOCOL_VERSION,
                session: spec.session.clone(),
                target: spec.target.clone(),
                bundle: spec.bundle.clone(),
                relay_root: spec.relay_root.clone(),
                harness_home: spec.harness_home.clone(),
                workspace_root: spec.workspace_root.clone(),
                repositories: spec.repositories.clone(),
                allow_empty_native: false,
                stage_path: stage_path.clone(),
                refresh_existing: false,
            },
            &SystemGit,
        )
        .unwrap();
        let packed_path = spec.relay_root.join("packed.zip");
        pack_checkpoint(&CheckpointPackSpec {
            protocol_version: CHECKPOINT_STAGING_PROTOCOL_VERSION,
            relay_root: spec.relay_root.clone(),
            stage_path,
            canonical_session: spec.canonical_session.clone(),
            output_path: packed_path.clone(),
        })
        .unwrap();
        let packed = read_archive_verified(&packed_path).unwrap();
        assert_eq!(packed.manifest, legacy.manifest);
        assert_eq!(packed.payloads, legacy.payloads);

        // Accepting the home alias must not relax the memory containment rule.
        let outside = temp.path().join("outside-memory");
        fs::create_dir_all(&outside).unwrap();
        fs::write(outside.join("MEMORY.md"), "must not be archived").unwrap();
        launch["project_memory"]["root"] = json!(outside);
        fs::write(
            spec.relay_root.join("launch.json"),
            serde_json::to_vec(&launch).unwrap(),
        )
        .unwrap();
        let error = export_checkpoint(&spec).unwrap_err();
        assert!(format!("{error:#}").contains("outside the harness home"));
    }
}

#[test]
fn a_managed_workspace_without_an_origin_checkpoints_with_the_origin_it_is_given() {
    // A checkout started without later history has no `origin` remote; the
    // controller supplies the URL the session was created from.
    let temp = tempfile::tempdir().unwrap();
    let (mut spec, archive_path) = fixture(temp.path());
    let repository = spec.workspace_root.join("app");
    let launch_base = git(&repository, &["rev-parse", "HEAD"]);
    git(&repository, &["remote", "remove", "origin"]);
    git(
        &repository,
        &["config", "--local", "mj.remoteWorkspace", "true"],
    );
    git(
        &repository,
        &["config", "--local", "mj.baseCommit", &launch_base],
    );
    spec.repositories[0].capture = CheckpointRepositoryCapture::RemoteWorkspace;
    fs::write(repository.join("review.md"), b"findings").unwrap();
    git(&repository, &["add", "."]);
    git(&repository, &["commit", "-m", "review notes"]);

    let error = export_checkpoint(&spec).unwrap_err();
    assert!(
        format!("{error:#}").contains("managed workspace has no Git origin"),
        "{error:#}"
    );
    assert!(!archive_path.exists());

    let origin = "https://github.com/example/app.git";
    spec.repositories[0].origin_override = Some(origin.into());
    export_checkpoint(&spec).unwrap();
    let archive = verify_archive_streaming(&archive_path).unwrap();
    let metadata = &archive.manifest.repositories[0].metadata;
    assert!(metadata.remote_workspace);
    assert_eq!(metadata.origin, origin);
    assert!(metadata.push_urls.is_empty());
    assert_eq!(metadata.base_commit, launch_base);
    assert_eq!(
        metadata.head_commit,
        git(&repository, &["rev-parse", "HEAD"])
    );
    // Capture reads the override; it does not give the checkout a remote.
    assert_eq!(git(&repository, &["remote"]), "");
}

#[test]
fn checkpoint_refuses_a_home_different_from_the_installed_worker() {
    let temp = tempfile::tempdir().unwrap();
    let (spec, _) = fixture(temp.path());
    let other = temp.path().join("another-home");
    fs::create_dir_all(&other).unwrap();
    fs::write(
        spec.relay_root.join("launch.json"),
        serde_json::to_vec(&json!({ "harness_home": other })).unwrap(),
    )
    .unwrap();
    let error = export_checkpoint(&spec).unwrap_err();
    assert!(
        format!("{error:#}").contains("does not match the installed worker"),
        "{error:#}"
    );
    assert!(!spec.output_path.exists());
}

#[test]
fn a_checkout_restore_lands_on_the_branch_the_caller_names() {
    let temp = tempfile::tempdir().unwrap();
    let (mut spec, archive_path) = fixture(temp.path());
    let repository = spec.workspace_root.join("app");
    let launch_base = git(&repository, &["rev-parse", "HEAD"]);
    let archived_origin = "https://archive-fetch.example.test/app.git";
    let archived_push_url = "https://archive-push.example.test/app.git";
    git(
        &repository,
        &["config", "--local", "remote.origin.url", archived_origin],
    );
    git(
        &repository,
        &[
            "config",
            "--local",
            "--replace-all",
            "remote.origin.pushurl",
            archived_push_url,
        ],
    );
    git(
        &repository,
        &["config", "--local", "push.default", "current"],
    );
    git(
        &repository,
        &["config", "--local", "push.autoSetupRemote", "true"],
    );
    git(
        &repository,
        &["config", "--local", "mj.remoteWorkspace", "true"],
    );
    git(
        &repository,
        &["config", "--local", "mj.baseCommit", &launch_base],
    );
    spec.repositories[0].capture = CheckpointRepositoryCapture::RemoteWorkspace;
    fs::write(repository.join("feature.txt"), b"session work").unwrap();
    git(&repository, &["add", "."]);
    git(&repository, &["commit", "-m", "session work"]);
    fs::write(repository.join("README.md"), b"edited").unwrap();
    let head = git(&repository, &["rev-parse", "HEAD"]);
    let archived_branch = git(&repository, &["rev-parse", "--abbrev-ref", "HEAD"]);
    export_checkpoint(&spec).unwrap();
    let archive = verify_archive_streaming(&archive_path).unwrap();
    assert!(archive.manifest.repositories[0].metadata.remote_workspace);
    assert_eq!(
        archive.manifest.repositories[0].metadata.origin,
        archived_origin
    );
    assert_eq!(
        archive.manifest.repositories[0].metadata.push_urls,
        vec![archived_push_url]
    );

    let host_origin = "https://host-fetch.example.test/app.git";
    let host_push_url = "https://host-push.example.test/app.git";
    git(
        &repository,
        &["config", "--local", "remote.origin.url", host_origin],
    );
    git(
        &repository,
        &[
            "config",
            "--local",
            "--replace-all",
            "remote.origin.pushurl",
            host_push_url,
        ],
    );
    git(
        &repository,
        &["config", "--local", "push.default", "simple"],
    );
    git(
        &repository,
        &["config", "--local", "push.autoSetupRemote", "false"],
    );
    git(
        &repository,
        &["config", "--local", "--unset-all", "mj.remoteWorkspace"],
    );
    git(
        &repository,
        &["config", "--local", "--unset-all", "mj.baseCommit"],
    );

    let checkout = temp.path().join("worktrees/session");
    git(
        &repository,
        &[
            "worktree",
            "add",
            "-b",
            "mj/session",
            &checkout.to_string_lossy(),
            "HEAD~1",
        ],
    );

    let notices =
        restore_single_repository_onto_branch(&archive_path, &checkout, "mj/session", &SystemGit)
            .unwrap();

    assert!(notices.is_empty());
    let _ = archived_branch;
    assert_eq!(git(&checkout, &["rev-parse", "HEAD"]), head);
    assert_eq!(
        git(&checkout, &["rev-parse", "--abbrev-ref", "HEAD"]),
        "mj/session"
    );
    assert_eq!(
        fs::read_to_string(checkout.join("README.md")).unwrap(),
        "edited",
        "the session's uncommitted work comes with it"
    );
    assert_eq!(
        git(
            &repository,
            &["config", "--local", "--get", "remote.origin.url"]
        ),
        host_origin,
        "host origin is unchanged by the raw restore"
    );
    assert_eq!(
        git(
            &repository,
            &["config", "--local", "--get-all", "remote.origin.pushurl"],
        ),
        host_push_url,
        "host push URL is unchanged by the raw restore"
    );
    assert_eq!(
        git(&repository, &["config", "--local", "--get", "push.default"]),
        "simple",
        "host push default is unchanged by the raw restore"
    );
    assert_eq!(
        git(
            &repository,
            &["config", "--local", "--get", "push.autoSetupRemote"],
        ),
        "false",
        "host automatic push setup is unchanged by the raw restore"
    );
    for key in ["mj.remoteWorkspace", "mj.baseCommit"] {
        let output = Command::new("git")
            .args(["config", "--local", "--get", key])
            .current_dir(&repository)
            .output()
            .unwrap();
        assert!(
            !output.status.success(),
            "host config unexpectedly has {key}"
        );
    }

    // Restoring onto the archived branch is exactly what the override
    // avoids: that branch is checked out in the user's own working tree.
    let error = restore_single_repository_onto_branch(
        &archive_path,
        &checkout,
        &archived_branch,
        &SystemGit,
    )
    .unwrap_err();
    assert!(
        format!("{error:#}").contains("restore committed branch"),
        "{error:#}"
    );
    assert_eq!(
        git(&checkout, &["rev-parse", "--abbrev-ref", "HEAD"]),
        "mj/session",
        "a rejected restore leaves the checkout on its session branch"
    );
    assert_eq!(
        fs::read_to_string(checkout.join("README.md")).unwrap(),
        "edited",
        "a rejected restore leaves the worktree unchanged"
    );
}

// Hard-won: 5dd34548: workspace restore could check out a branch already held by another worktree or return a raw Git error.
// Hard-won: d1e6bd62c: Git 2.25 has no `worktree list -z`, so the occupied-branch check failed.
#[test]
fn a_workspace_restore_refuses_a_branch_checked_out_in_another_worktree() {
    let temp = tempfile::tempdir().unwrap();
    let (spec, archive_path) = fixture(temp.path());
    let repository = spec.workspace_root.join("app");
    fs::write(repository.join("feature.txt"), b"session work").unwrap();
    git(&repository, &["add", "."]);
    git(&repository, &["commit", "-m", "session work"]);
    let archived_branch = git(&repository, &["rev-parse", "--abbrev-ref", "HEAD"]);
    export_checkpoint(&spec).unwrap();

    // The restore destination is a sibling worktree of the same repository,
    // so the archived branch is already owned by the main checkout.
    let restore_root = temp.path().join("restore-workspace");
    let destination = restore_root.join("app");
    git(
        &repository,
        &[
            "worktree",
            "add",
            "-b",
            "mj/session",
            &destination.to_string_lossy(),
            "HEAD~1",
        ],
    );
    let before = git(&destination, &["rev-parse", "HEAD"]);

    let error = restore_repositories(&archive_path, &restore_root, &crate::test_support::Git231)
        .unwrap_err();

    assert!(
        format!("{error:#}").contains("is checked out in another worktree"),
        "{error:#}"
    );
    assert_eq!(
        git(&destination, &["rev-parse", "--abbrev-ref", "HEAD"]),
        "mj/session",
        "a rejected restore leaves the destination on its own branch"
    );
    assert_eq!(
        git(&destination, &["rev-parse", "HEAD"]),
        before,
        "a rejected restore leaves the destination checkout unchanged"
    );
    assert_eq!(
        git(&repository, &["rev-parse", "--abbrev-ref", "HEAD"]),
        archived_branch
    );
}

/// A session whose project is a subdirectory of its checkout still owns the
/// whole checkout: Stop deletes a managed worktree, so work anywhere in it has
/// to travel in the archive and come back at the same place in the checkout.
// Hard-won: c4322938: stop and resume lost tracked and untracked work outside the project subdirectory.
#[test]
fn a_subdirectory_session_restores_work_across_its_whole_checkout() {
    let temp = tempfile::tempdir().unwrap();
    let (mut spec, archive_path) = fixture(temp.path());
    let repository = spec.workspace_root.join("app");
    fs::create_dir_all(repository.join("docs")).unwrap();
    fs::write(repository.join("docs/guide.md"), b"guide").unwrap();
    git(&repository, &["add", "."]);
    git(&repository, &["commit", "-m", "docs"]);
    let base = git(&repository, &["rev-parse", "HEAD"]);
    let checkout = temp.path().join("clones/session");
    git(
        &repository,
        &[
            "worktree",
            "add",
            "-b",
            "mj/session",
            &checkout.to_string_lossy(),
            "HEAD",
        ],
    );
    fs::write(checkout.join("README.md"), b"edited at the root").unwrap();
    fs::write(checkout.join("docs/guide.md"), b"staged in docs").unwrap();
    git(&checkout, &["add", "docs/guide.md"]);
    fs::write(checkout.join("notes.txt"), b"untracked at the root").unwrap();
    fs::write(checkout.join("docs/draft.md"), b"untracked in docs").unwrap();
    // The controller describes a subdirectory project by its parent and its
    // own name, so the repository the worker captures is `<checkout>/docs`.
    spec.workspace_root = checkout.clone();
    spec.repositories[0].relative_destination = "docs".into();
    spec.repositories[0].capture = CheckpointRepositoryCapture::DeltaFrom { base_commit: base };
    export_checkpoint(&spec).unwrap();
    // An older build would unpack the untracked files inside `docs`; the
    // schema makes it refuse the archive instead.
    assert_eq!(
        read_archive_verified(&archive_path)
            .unwrap()
            .manifest
            .schema_version,
        crate::archive::ARCHIVE_SCHEMA_VERSION_CHECKOUT_SUBDIRECTORY
    );

    let assert_restored = |restored: &Path| {
        let read = |path: &str| fs::read_to_string(restored.join(path)).ok();
        let files =
            ["notes.txt", "docs/draft.md", "draft.md", "README.md"].map(|path| (path, read(path)));
        assert_eq!(
            files,
            [
                ("notes.txt", Some("untracked at the root".to_owned())),
                ("docs/draft.md", Some("untracked in docs".to_owned())),
                ("draft.md", None),
                ("README.md", Some("edited at the root".to_owned())),
            ],
            "work in {}",
            restored.display()
        );
        assert_eq!(
            git(restored, &["diff", "--cached", "--name-only"]),
            "docs/guide.md",
            "the staged change is staged again"
        );
    };

    // Stop removes the managed worktree. An in-place resume recreates it from
    // the retained branch and restores the archive through the project
    // directory, in the same parent-and-name layout the export used.
    git(
        &repository,
        &["worktree", "remove", "--force", &checkout.to_string_lossy()],
    );
    git(
        &repository,
        &["worktree", "add", &checkout.to_string_lossy(), "mj/session"],
    );
    restore_repositories(&archive_path, &checkout, &SystemGit).unwrap();
    assert_restored(&checkout);

    // A restore onto a named branch is handed the checkout's top level.
    let other = temp.path().join("clones/other");
    git(
        &repository,
        &[
            "worktree",
            "add",
            "-b",
            "mj/other",
            &other.to_string_lossy(),
            "mj/session",
        ],
    );
    restore_single_repository_onto_branch(&archive_path, &other, "mj/other", &SystemGit).unwrap();
    assert_restored(&other);
}

/// Agents make linked worktrees inside their checkout (`git worktree add
/// .mj/lanes/x`); a recovery copy must carry each one's HEAD, index, files and
/// lock, and bring them back at the same place.
#[test]
fn linked_worktrees_inside_a_clone_survive_a_recovery_copy() {
    let temp = tempfile::tempdir().unwrap();
    let (mut spec, archive_path) = fixture(temp.path());
    let repository = spec.workspace_root.join("app");
    let base = git(&repository, &["rev-parse", "HEAD"]);
    spec.repositories[0].capture = CheckpointRepositoryCapture::ManagedClone {
        base_commit: base.clone(),
    };
    let configure = |directory: &Path| {
        git(directory, &["config", "user.email", "hel@example.test"]);
        git(directory, &["config", "user.name", "Hel Test"]);
    };
    // A lane on its own branch with a commit, a staged edit, an unstaged
    // edit and an untracked file with a non-ASCII name.
    git(
        &repository,
        &["worktree", "add", ".mj/lanes/a", "-b", "lane-a"],
    );
    let lane_a = repository.join(".mj/lanes/a");
    configure(&lane_a);
    fs::write(lane_a.join("a.txt"), b"committed in a\n").unwrap();
    git(&lane_a, &["add", "a.txt"]);
    git(&lane_a, &["commit", "-m", "lane a"]);
    fs::write(lane_a.join("README.md"), b"staged in a\n").unwrap();
    git(&lane_a, &["add", "README.md"]);
    fs::write(lane_a.join("a.txt"), b"unstaged in a\n").unwrap();
    fs::write(lane_a.join("ü-notes.txt"), b"untracked in a\n").unwrap();
    // A lane nested inside the first one.
    git(&lane_a, &["worktree", "add", ".mj/lanes/c", "-b", "lane-c"]);
    fs::write(lane_a.join(".mj/lanes/c/c.txt"), b"untracked in c\n").unwrap();
    // A detached lane whose HEAD is a commit no ref holds.
    git(&repository, &["worktree", "add", "--detach", ".mj/lanes/d"]);
    let lane_d = repository.join(".mj/lanes/d");
    configure(&lane_d);
    fs::write(lane_d.join("d.txt"), b"only d holds this\n").unwrap();
    git(&lane_d, &["add", "d.txt"]);
    git(&lane_d, &["commit", "-m", "detached lane"]);
    // A locked lane, and a registered lane whose directory is gone.
    git(
        &repository,
        &["worktree", "add", ".mj/lanes/l", "-b", "lane-l"],
    );
    git(
        &repository,
        &["worktree", "lock", "--reason", "busy", ".mj/lanes/l"],
    );
    git(
        &repository,
        &["worktree", "add", ".mj/lanes/x", "-b", "lane-x"],
    );
    fs::remove_dir_all(repository.join(".mj/lanes/x")).unwrap();
    fs::write(
        repository.join("keep.txt"),
        b"untracked in the main checkout\n",
    )
    .unwrap();

    export_checkpoint(&spec).unwrap();
    let archive = read_archive_verified(&archive_path).unwrap();
    assert_eq!(
        archive.manifest.schema_version,
        crate::archive::ARCHIVE_SCHEMA_VERSION_LINKED_WORKTREES
    );
    let recorded = archive.manifest.repositories[0]
        .linked_worktrees
        .iter()
        .map(|worktree| worktree.metadata.path.clone())
        .collect::<Vec<_>>();
    assert_eq!(
        recorded,
        [
            ".mj/lanes/a",
            ".mj/lanes/a/.mj/lanes/c",
            ".mj/lanes/d",
            ".mj/lanes/l"
        ]
        .map(PathBuf::from),
        "the missing lane is left out and parents come before children"
    );
    let main_tar = archive
        .payload_by_role(&PayloadRole::GitUntrackedTar {
            repository_id: "app".into(),
        })
        .unwrap();
    let main_files = tar::Archive::new(std::io::Cursor::new(main_tar))
        .entries()
        .unwrap()
        .map(|entry| entry.unwrap().path().unwrap().into_owned())
        .collect::<Vec<_>>();
    assert_eq!(
        main_files,
        [PathBuf::from("keep.txt")],
        "lane contents travel as the lanes' own entries"
    );
    assert_eq!(
        git(&repository, &["for-each-ref", "refs/mj-checkpoint"]),
        "",
        "the capture removes its temporary refs"
    );

    let restored_root = temp.path().join("restored");
    fs::create_dir(&restored_root).unwrap();
    git(
        &restored_root,
        &["clone", repository.to_str().unwrap(), "app"],
    );
    restore_repositories(&archive_path, &restored_root, &SystemGit).unwrap();
    let restored = restored_root.join("app");
    for lane in [
        ".mj/lanes/a",
        ".mj/lanes/a/.mj/lanes/c",
        ".mj/lanes/d",
        ".mj/lanes/l",
    ] {
        let (source, copy) = (repository.join(lane), restored.join(lane));
        assert_eq!(
            git(&copy, &["rev-parse", "HEAD"]),
            git(&source, &["rev-parse", "HEAD"]),
            "{lane} HEAD"
        );
        let branch = |directory: &Path| {
            let output = std::process::Command::new("git")
                .args(["symbolic-ref", "--quiet", "HEAD"])
                .current_dir(directory)
                .output()
                .unwrap();
            String::from_utf8(output.stdout).unwrap().trim().to_owned()
        };
        assert_eq!(branch(&copy), branch(&source), "{lane} branch");
        assert_eq!(
            git(&copy, &["status", "--porcelain"]),
            git(&source, &["status", "--porcelain"]),
            "{lane} status"
        );
        assert_eq!(
            git(&copy, &["diff", "--cached"]),
            git(&source, &["diff", "--cached"]),
            "{lane} index"
        );
        assert_eq!(
            git(&copy, &["diff"]),
            git(&source, &["diff"]),
            "{lane} worktree"
        );
    }
    assert_eq!(
        fs::read(restored.join(".mj/lanes/a/ü-notes.txt")).unwrap(),
        b"untracked in a\n"
    );
    let lock = |checkout: &Path| {
        let directory = git(
            checkout,
            &["rev-parse", "--path-format=absolute", "--git-dir"],
        );
        fs::read_to_string(Path::new(&directory).join("locked"))
            .ok()
            .map(|reason| reason.trim_end().to_owned())
    };
    assert_eq!(lock(&restored.join(".mj/lanes/l")).as_deref(), Some("busy"));
    assert_eq!(lock(&restored.join(".mj/lanes/d")), None);
    assert!(!restored.join(".mj/lanes/x").exists());
    assert_eq!(git(&restored, &["for-each-ref", "refs/mj-checkpoint"]), "");

    // A retried restore finds the worktrees it already made and leaves them.
    let snapshot = crate::checkpoint::restore::archived_repository_snapshot(
        &archive,
        &archive.manifest.repositories[0],
    )
    .unwrap();
    crate::archive::restore_linked_worktrees_for_test(
        &SystemGit,
        &restored,
        &snapshot.linked_worktrees,
    )
    .unwrap();
    assert_eq!(
        fs::read(restored.join(".mj/lanes/a/a.txt")).unwrap(),
        b"unstaged in a\n"
    );
}

/// A managed worktree's bundle is empty when its own HEAD has nothing beyond
/// the base, yet a lane's commits, branch-held or detached, must still travel.
#[test]
fn linked_worktree_commits_travel_when_the_checkout_has_none_of_its_own() {
    let temp = tempfile::tempdir().unwrap();
    let (spec, archive_path) = fixture(temp.path());
    let repository = spec.workspace_root.join("app");
    for (lane, arguments) in [
        ("branch", ["-b", "lane-branch"].as_slice()),
        ("detached", ["--detach"].as_slice()),
    ] {
        let path = format!(".mj/lanes/{lane}");
        let mut add = vec!["worktree", "add", path.as_str()];
        add.extend(arguments);
        git(&repository, &add);
        let directory = repository.join(&path);
        git(&directory, &["config", "user.email", "hel@example.test"]);
        git(&directory, &["config", "user.name", "Hel Test"]);
        fs::write(directory.join(format!("{lane}.txt")), lane.as_bytes()).unwrap();
        git(&directory, &["add", "."]);
        git(&directory, &["commit", "-m", lane]);
    }
    export_checkpoint(&spec).unwrap();

    let restored_root = temp.path().join("restored");
    fs::create_dir(&restored_root).unwrap();
    git(
        &restored_root,
        &["clone", repository.to_str().unwrap(), "app"],
    );
    restore_repositories(&archive_path, &restored_root, &SystemGit).unwrap();
    let restored = restored_root.join("app");
    for lane in ["branch", "detached"] {
        let (source, copy) = (
            repository.join(format!(".mj/lanes/{lane}")),
            restored.join(format!(".mj/lanes/{lane}")),
        );
        assert_eq!(
            git(&copy, &["rev-parse", "HEAD"]),
            git(&source, &["rev-parse", "HEAD"]),
            "{lane} HEAD"
        );
    }
    assert_eq!(
        git(
            &restored.join(".mj/lanes/branch"),
            &["branch", "--show-current"]
        ),
        "lane-branch"
    );
    assert_eq!(
        git(
            &restored.join(".mj/lanes/detached"),
            &["branch", "--show-current"]
        ),
        ""
    );
}

/// A retry skips a worktree that already sits at its recorded commit, so a
/// restore that failed after `worktree add` must not leave one behind.
#[test]
fn a_linked_worktree_that_fails_to_restore_leaves_nothing_for_a_retry_to_skip() {
    let temp = tempfile::tempdir().unwrap();
    let (spec, _) = fixture(temp.path());
    let repository = spec.workspace_root.join("app");
    let head = git(&repository, &["rev-parse", "HEAD"]);
    let mut snapshot = crate::archive::LinkedWorktreeSnapshot {
        metadata: mj_core::archive::LinkedWorktreeMetadata {
            path: PathBuf::from(".mj/lanes/a"),
            head_commit: head,
            branch: None,
            lock_reason: None,
            git_operation: None,
        },
        staged_patch: b"this is not a patch\n".to_vec(),
        unstaged_patch: Vec::new(),
        untracked_tar: Vec::new(),
        operation_payloads: None,
    };
    let restore = |snapshot: &crate::archive::LinkedWorktreeSnapshot| {
        crate::archive::restore_linked_worktrees_for_test(
            &SystemGit,
            &repository,
            std::slice::from_ref(snapshot),
        )
    };
    restore(&snapshot).unwrap_err();
    assert!(!repository.join(".mj/lanes/a").exists());
    assert!(!git(&repository, &["worktree", "list"]).contains("lanes/a"));

    snapshot.staged_patch = Vec::new();
    restore(&snapshot).unwrap();
    assert!(repository.join(".mj/lanes/a/README.md").exists());
}

fn copy_archive_with_schema(source: &Path, destination: &Path, schema_version: u32) {
    let source = File::open(source).unwrap();
    let mut archive = zip::ZipArchive::new(source).unwrap();
    let mut entries = Vec::new();
    for index in 0..archive.len() {
        let mut entry = archive.by_index(index).unwrap();
        let name = entry.name().to_owned();
        let mode = entry.unix_mode().unwrap_or(0o600);
        let mut body = Vec::new();
        entry.read_to_end(&mut body).unwrap();
        if name == "manifest.json" {
            let mut manifest: Value = serde_json::from_slice(&body).unwrap();
            manifest["schema_version"] = json!(schema_version);
            body = serde_json::to_vec_pretty(&manifest).unwrap();
        }
        entries.push((name, mode, body));
    }
    let output = File::create(destination).unwrap();
    let mut writer = zip::ZipWriter::new(output);
    for (name, mode, body) in entries {
        writer
            .start_file(
                name,
                zip::write::SimpleFileOptions::default().unix_permissions(mode),
            )
            .unwrap();
        writer.write_all(&body).unwrap();
    }
    writer.finish().unwrap();
}

fn copy_archive_with_canonical_session(
    source: &Path,
    destination: &Path,
    canonical_session: &CanonicalSessionSnapshot,
) {
    let source = File::open(source).unwrap();
    let mut archive = zip::ZipArchive::new(source).unwrap();
    let mut entries = Vec::new();
    for index in 0..archive.len() {
        let mut entry = archive.by_index(index).unwrap();
        let name = entry.name().to_owned();
        let mode = entry.unix_mode().unwrap_or(0o600);
        let mut body = Vec::new();
        entry.read_to_end(&mut body).unwrap();
        entries.push((name, mode, body));
    }

    let canonical_body = serde_json::to_vec_pretty(canonical_session).unwrap();
    let canonical_sha256 = lower_hex(Sha256::digest(&canonical_body));
    entries
        .iter_mut()
        .find(|(name, _, _)| name == "canonical/session.json")
        .unwrap()
        .2 = canonical_body.clone();
    let manifest_body = &mut entries
        .iter_mut()
        .find(|(name, _, _)| name == "manifest.json")
        .unwrap()
        .2;
    let mut manifest: Value = serde_json::from_slice(manifest_body).unwrap();
    let descriptor = manifest["payloads"]
        .as_array_mut()
        .unwrap()
        .iter_mut()
        .find(|payload| payload["path"] == "canonical/session.json")
        .unwrap();
    descriptor["size"] = json!(canonical_body.len());
    descriptor["sha256"] = json!(canonical_sha256);
    *manifest_body = serde_json::to_vec_pretty(&manifest).unwrap();

    let output = File::create(destination).unwrap();
    let mut writer = zip::ZipWriter::new(output);
    for (name, mode, body) in entries {
        writer
            .start_file(
                name,
                zip::write::SimpleFileOptions::default().unix_permissions(mode),
            )
            .unwrap();
        writer.write_all(&body).unwrap();
    }
    writer.finish().unwrap();
}

fn assert_canonical_restore_rejected_before_mutation(
    spec: &CheckpointExportSpec,
    invalid_archive: &Path,
    canonical_session: &CanonicalSessionSnapshot,
    expected_error: &str,
) {
    copy_archive_with_canonical_session(&spec.output_path, invalid_archive, canonical_session);
    let readme = spec.workspace_root.join("app/README.md");
    let before = fs::read(&readme).unwrap();
    let relay_root = invalid_archive.with_extension("relay");
    let harness_home = invalid_archive.with_extension("harness");

    let error = restore_checkpoint(
        &CheckpointRestoreSpec {
            report_root: None,
            archive_path: invalid_archive.to_path_buf(),
            workspace_root: spec.workspace_root.clone(),
            relay_root: relay_root.clone(),
            harness_home: harness_home.clone(),
            restore_repositories: true,
            restore_native: true,
            queue_policy: QueueRestorePolicy::Restore,
            primary_repository_root: None,
        },
        &SystemGit,
    )
    .unwrap_err();

    assert!(format!("{error:#}").contains(expected_error), "{error:#}");
    assert_eq!(fs::read(&readme).unwrap(), before);
    assert!(!relay_root.exists());
    assert!(!harness_home.exists());
}

/// A turn review keeps its whole world — profile, native session and
/// relay — inside the primary worker root. A v1 checkpoint is single
/// session, so none of it may end up in the archive.
#[test]
fn a_checkpoint_excludes_everything_the_reviewer_owns() {
    let temp = tempfile::tempdir().unwrap();
    let (spec, _) = fixture(temp.path());
    let reviewer = spec.relay_root.join("reviewer");
    let reviewer_home = reviewer.join("profile");
    // A reviewer that ran: a staged profile with its own native rollout,
    // its own relay journal, and its own supervisor spec.
    let reviewer_native = reviewer_home.join("sessions/2026/08/09");
    fs::create_dir_all(&reviewer_native).unwrap();
    fs::write(
        reviewer_native.join("rollout-reviewer-native.jsonl"),
        b"reviewer native session",
    )
    .unwrap();
    fs::create_dir_all(reviewer.join("relay-journal")).unwrap();
    fs::write(
        reviewer.join("relay-journal/active.jsonl"),
        b"reviewer relay events",
    )
    .unwrap();
    fs::write(reviewer.join("relay-state.json"), b"reviewer relay state").unwrap();
    fs::write(reviewer.join("acp-supervisor.json"), b"reviewer bridge").unwrap();

    export_checkpoint(&spec).unwrap();

    let archive = read_archive_verified(&spec.output_path).unwrap();
    let native = archive
        .manifest
        .payloads
        .iter()
        .filter_map(|payload| match &payload.role {
            PayloadRole::NativeArtifact { relative_path } => {
                Some(relative_path.to_string_lossy().into_owned())
            }
            _ => None,
        })
        .collect::<Vec<_>>();
    assert!(
        native.iter().all(|path| !path.contains("reviewer")),
        "a reviewer's files must stay out of the checkpoint: {native:?}"
    );
    let bytes = fs::read(&spec.output_path).unwrap();
    for secret in [
        b"reviewer native session".as_slice(),
        b"reviewer relay events".as_slice(),
        b"reviewer relay state".as_slice(),
    ] {
        assert!(
            !bytes.windows(secret.len()).any(|window| window == secret),
            "the archive must not carry the reviewer's content"
        );
    }
    // The primary's own native session is still captured, so this proves
    // exclusion rather than an export that captured nothing.
    assert!(
        !native.is_empty(),
        "the primary's native session must still be exported"
    );
}

/// R18: a checkout that records a nested repository as a bare gitlink, with
/// no `.gitmodules` entry, could not be suspended: the submodule check failed
/// on a gitlink Git has no URL for. The gitlink is now recorded as the
/// commit it points to.
// Hard-won: 4d80f0eb: an unregistered gitlink made checkpoint fail with Git’s missing .gitmodules URL error.
#[test]
fn a_gitlink_without_a_gitmodules_entry_does_not_block_the_checkpoint() {
    let temp = tempfile::tempdir().unwrap();
    let (spec, _) = fixture(temp.path());
    let repository = spec.workspace_root.join("app");
    let nested = repository.join("vendor/tool");
    fs::create_dir_all(&nested).unwrap();
    git(&nested, &["init", "-q"]);
    git(
        &nested,
        &[
            "-c",
            "user.email=hel@example.test",
            "-c",
            "user.name=Hel Test",
            "commit",
            "-q",
            "--allow-empty",
            "-m",
            "tool",
        ],
    );
    let head = git(&nested, &["rev-parse", "HEAD"]);
    git(
        &repository,
        &[
            "update-index",
            "--add",
            "--cacheinfo",
            &format!("160000,{head},vendor/tool"),
        ],
    );
    git(&repository, &["commit", "-q", "-m", "record the tool"]);

    export_checkpoint(&spec).expect("an unregistered gitlink is recorded, not refused");
}

#[test]
fn raw_project_export_keeps_git_metadata_without_git_contents() {
    let temp = tempfile::tempdir().unwrap();
    let (mut spec, _) = fixture(temp.path());
    spec.repositories[0].capture = CheckpointRepositoryCapture::MetadataOnly;
    let repository = spec.workspace_root.join("app");
    fs::write(repository.join("README.md"), b"dirty").unwrap();
    fs::write(repository.join("untracked.txt"), b"untracked").unwrap();

    export_checkpoint(&spec).unwrap();
    let archive = read_archive_verified(&spec.output_path).unwrap();
    let repository = &archive.manifest.repositories[0];
    assert_eq!(
        repository.metadata.base_commit,
        repository.metadata.head_commit
    );
    for role in [
        PayloadRole::GitBundle {
            repository_id: "app".into(),
        },
        PayloadRole::GitStagedPatch {
            repository_id: "app".into(),
        },
        PayloadRole::GitUnstagedPatch {
            repository_id: "app".into(),
        },
        PayloadRole::GitUntrackedTar {
            repository_id: "app".into(),
        },
    ] {
        assert!(archive.payload_by_role(&role).unwrap().is_empty());
    }
}

// Hard-won: 32a2ba2bf: raw checkpoints bundled full history and blocked shared-checkout resumes.
#[test]
fn raw_checkpoint_restores_review_refs_and_declares_the_new_schema() {
    let temp = tempfile::tempdir().unwrap();
    let (mut spec, _) = fixture(temp.path());
    spec.repositories[0].capture = CheckpointRepositoryCapture::MetadataOnly;
    let source = spec.workspace_root.join("app");
    let head = git(&source, &["rev-parse", "HEAD"]);
    let session = spec.session.id.clone();
    let baseline = "refs/mj/review-baseline";
    let start = format!(
        "refs/mj/session-start/{}/{}",
        mj_core::hex::lower_hex(Sha256::digest(session.as_bytes())),
        mj_core::hex::lower_hex(Sha256::digest(baseline.as_bytes()))
    );
    fs::write(source.join("README.md"), b"review baseline\n").unwrap();
    let tree = crate::test_support::fixture_tree_with_edit(&source, "README.md");
    let point = crate::archive::record_review_point(
        &SystemGit,
        &source,
        &crate::archive::ReviewPoint {
            tree: tree.clone(),
            head: Some(head.clone()),
            reflog: None,
            pending: Vec::new(),
            session: Some(session),
        },
    )
    .unwrap();
    let reviewed = format!("refs/mj/reviewed/{tree}");
    let overridden = format!("refs/mj/overridden/{tree}");
    for (name, object) in [
        (baseline, &point),
        (&start, &head),
        (&reviewed, &head),
        (&overridden, &head),
    ] {
        git(&source, &["update-ref", name, object]);
    }
    export_checkpoint(&spec).unwrap();
    let archive = read_archive_verified(&spec.output_path).unwrap();
    assert_eq!(
        archive.manifest.schema_version,
        crate::archive::ARCHIVE_SCHEMA_VERSION_REVIEW_REFS
    );
    assert!(
        archive
            .payload_by_role(&PayloadRole::GitBundle {
                repository_id: "app".into()
            })
            .unwrap()
            .is_empty()
    );
    let destination = temp.path().join("destination");
    git(
        temp.path(),
        &[
            "clone",
            "--no-local",
            "--quiet",
            source.to_str().unwrap(),
            destination.to_str().unwrap(),
        ],
    );
    let missing = SystemGit
        .run(
            &destination,
            &GitCommand {
                arguments: ["cat-file", "-e", &point].map(Into::into).to_vec(),
                ..Default::default()
            },
        )
        .unwrap();
    assert_ne!(missing.status, 0);
    // The raw archive imports no objects. Missing baseline objects are skipped,
    // while commit refs whose objects remain locally available are recreated.
    restore_single_repository_into_checkout(&spec.output_path, &destination, &SystemGit).unwrap();
    assert_eq!(git(&destination, &["for-each-ref", baseline]), "");
    for name in [&start, &reviewed, &overridden] {
        assert_eq!(git(&destination, &["rev-parse", name]), head);
    }
    // Move transports workspace files separately and disables repository
    // restore. Its session handoff must still install durable review refs.
    fs::write(source.join("README.md"), b"staged live work\n").unwrap();
    git(&source, &["add", "README.md"]);
    fs::write(source.join("README.md"), b"unstaged live work\n").unwrap();
    let index = git(&source, &["ls-files", "--stage"]);
    for name in [baseline, &start, &reviewed] {
        git(&source, &["update-ref", "-d", name]);
    }
    restore_into(temp.path(), &spec, false);
    for (name, object) in [(&start, &head), (&reviewed, &head)] {
        assert_eq!(git(&source, &["rev-parse", name]), *object);
    }
    // The old pin was not archived, so no restore brings it back.
    assert_eq!(git(&source, &["for-each-ref", baseline]), "");
    let foreign = crate::archive::record_review_point(
        &SystemGit,
        &source,
        &crate::archive::ReviewPoint {
            tree: git(&source, &["rev-parse", "HEAD^{tree}"]),
            head: Some(head.clone()),
            reflog: None,
            pending: Vec::new(),
            session: Some("other-session".into()),
        },
    )
    .unwrap();
    git(&source, &["update-ref", baseline, &foreign]);
    // Ordinary raw resumes and Move handoffs can share the active checkout.
    // Neither may refuse or replace another session's pin.
    restore_into(&temp.path().join("shared-resume"), &spec, false);
    assert_eq!(git(&source, &["rev-parse", baseline]), foreign);
    assert_eq!(git(&source, &["ls-files", "--stage"]), index);
    assert_eq!(
        fs::read(source.join("README.md")).unwrap(),
        b"unstaged live work\n"
    );
}

#[test]
fn session_delta_without_origin_refs_repairs_once_then_fails() {
    let temp = tempfile::tempdir().unwrap();
    let (mut spec, _) = fixture(temp.path());
    spec.repositories[0].capture = CheckpointRepositoryCapture::SessionDelta;
    let git = RecordingGit::with_fetch_failure();

    let error = export_checkpoint_with_git(&spec, &git).unwrap_err();

    assert_eq!(git.fetches(), 1);
    let error = format!("{error:#}");
    assert!(
        error.contains("repository 'app' has no origin refs"),
        "{error}"
    );
    assert!(error.contains("refusing to bundle full history"), "{error}");
    assert!(error.contains("repair fetch failed"), "{error}");
}

#[test]
fn remote_workspace_capture_uses_immutable_marker_base_after_origin_moves() {
    let temp = tempfile::tempdir().unwrap();
    let (mut spec, _) = fixture(temp.path());
    let repository = spec.workspace_root.join("app");
    let base = git(&repository, &["rev-parse", "HEAD"]);
    git(&repository, &["switch", "-q", "-c", "mj/remote-session"]);
    git(
        &repository,
        &["config", "--local", "mj.remoteWorkspace", "true"],
    );
    git(&repository, &["config", "--local", "mj.baseCommit", &base]);
    let push_url = "https://push.example.test/repo.git";
    git(
        &repository,
        &[
            "config",
            "--local",
            "--add",
            "remote.origin.pushurl",
            push_url,
        ],
    );
    fs::write(repository.join("session.txt"), b"published session\n").unwrap();
    git(&repository, &["add", "session.txt"]);
    git(&repository, &["commit", "-qm", "session work"]);
    let head = git(&repository, &["rev-parse", "HEAD"]);
    // Make origin-tracking history appear current. A managed checkpoint
    // must still carry the commit because it uses mj.baseCommit.
    git(
        &repository,
        &["update-ref", "refs/remotes/origin/main", &head],
    );

    spec.repositories[0].capture = CheckpointRepositoryCapture::RemoteWorkspace;
    let repositories = collect_checkpoint_repositories(
        &spec.workspace_root,
        &spec.repositories,
        &SystemGit,
        temp.path(),
    )
    .unwrap();
    let snapshot = &repositories[0];
    assert!(snapshot.metadata.remote_workspace);
    assert_eq!(snapshot.metadata.base_commit, base);
    assert_eq!(snapshot.metadata.head_commit, head);
    assert_eq!(snapshot.metadata.push_urls, vec![push_url.to_owned()]);
    assert!(crate::archive::RepositoryPayload::size(&snapshot.committed_bundle).unwrap() > 0);
}

#[test]
fn invalid_canonical_session_is_rejected_before_repository_repair() {
    let temp = tempfile::tempdir().unwrap();
    let (mut spec, _) = fixture(temp.path());
    spec.repositories[0].capture = CheckpointRepositoryCapture::SessionDelta;
    spec.canonical_session.session.execution =
        CanonicalExecutionState::Running { started_at_ms: 3 };
    let git = RecordingGit::with_fetch_failure();

    let error = export_checkpoint_with_git(&spec, &git).unwrap_err();

    assert!(format!("{error:#}").contains("not idle at the checkpoint barrier"));
    assert_eq!(git.fetches(), 0);
    assert!(!spec.output_path.exists());
}

#[test]
fn session_delta_export_succeeds_when_the_repair_fetch_restores_origin_refs() {
    let temp = tempfile::tempdir().unwrap();
    let (mut spec, _) = fixture(temp.path());
    spec.repositories[0].capture = CheckpointRepositoryCapture::SessionDelta;
    let repository = spec.workspace_root.join("app");
    let origin = temp.path().join("origin.git");
    git(
        &spec.workspace_root,
        &["clone", "-q", "--bare", "app", origin.to_str().unwrap()],
    );
    git(
        &repository,
        &["remote", "set-url", "origin", origin.to_str().unwrap()],
    );
    fs::write(repository.join("later.txt"), b"later").unwrap();
    git(&repository, &["add", "."]);
    git(&repository, &["commit", "-qm", "later"]);
    let git_runner = RecordingGit::forwarding();

    export_checkpoint_with_git(&spec, &git_runner).unwrap();

    assert_eq!(git_runner.fetches(), 1);
    let archive = read_archive_verified(&spec.output_path).unwrap();
    assert_eq!(archive.manifest.repositories[0].metadata.base_commit, "");
    assert!(
        !archive
            .payload_by_role(&PayloadRole::GitBundle {
                repository_id: "app".into(),
            })
            .unwrap()
            .is_empty()
    );
}

#[test]
fn raw_project_without_git_metadata_fails_checkpoint_export() {
    let temp = tempfile::tempdir().unwrap();
    let (mut spec, _) = fixture(temp.path());
    spec.repositories[0].capture = CheckpointRepositoryCapture::MetadataOnly;
    fs::remove_dir_all(spec.workspace_root.join("app/.git")).unwrap();

    let error = export_checkpoint(&spec).unwrap_err();

    assert!(format!("{error:#}").contains("repository has no valid Git HEAD"));
}

// Hard-won: bd5c08f6: a slow export gave no phase timing in daemon logs.
#[test]
fn export_reports_phase_timings_to_the_controller() {
    let temp = tempfile::tempdir().unwrap();
    let (spec, _) = fixture(temp.path());
    let git_runner = RecordingGit::forwarding();

    let exported = export_checkpoint_with_git(&spec, &git_runner).unwrap();

    let timings = exported.timings.expect("export reports its phase timings");
    assert!(
        timings.total_ms
            >= timings
                .native_ms
                .max(timings.repositories_ms)
                .max(timings.archive_ms),
        "{timings:?}"
    );
}

#[test]
fn target_checkpoint_from_a_worker_without_timings_still_decodes() {
    let target = serde_json::from_value::<TargetCheckpoint>(json!({
        "path": "/worker/checkpoint.hel.zip",
        "sha256": "abc",
        "event_frontier": 7,
        "event_frontier_digest": "def"
    }))
    .unwrap();

    assert_eq!(target.timings, None);
    // The field is also absent from the wire form when nothing measured it.
    let encoded = serde_json::to_value(&target).unwrap();
    assert!(encoded.get("timings").is_none(), "{encoded}");
}

#[test]
fn checkpoint_wire_requires_the_new_capture_mode_and_rejects_legacy_fields() {
    let legacy = serde_json::from_value::<CheckpointRepositorySpec>(json!({
        "id": "app",
        "relative_destination": "app",
        "base_commit": "HEAD"
    }));
    assert!(legacy.is_err());

    let repository: CheckpointRepositorySpec = serde_json::from_value(json!({
        "id": "app",
        "relative_destination": "app",
        "capture": { "mode": "delta_from", "base_commit": "HEAD" },
        "origin_override": null
    }))
    .unwrap();
    assert_eq!(
        repository.capture,
        CheckpointRepositoryCapture::DeltaFrom {
            base_commit: "HEAD".into()
        }
    );

    let mixed = serde_json::from_value::<CheckpointRepositorySpec>(json!({
        "id": "app",
        "relative_destination": "app",
        "capture": { "mode": "session_delta" },
        "origin_override": null,
        "session_delta": true
    }));
    assert!(mixed.is_err());

    // The compatibility reset does not reinterpret the old event frontier.
    let target = serde_json::from_value::<TargetCheckpoint>(json!({
        "path": "/worker/checkpoint.hel.zip",
        "sha256": "abc",
        "event_sequence": 7,
        "full_history_fallbacks": ["app"]
    }));
    assert!(target.is_err());

    let restore = json!({
        "archive_path": "/relay/checkpoint.hel.zip",
        "workspace_root": "/workspace",
        "relay_root": "/relay",
        "harness_home": "/harness",
        "restore_repositories": true,
        "restore_native": true,
        "discard_queued_prompts": false
    });
    let decoded = serde_json::from_value::<CheckpointRestoreSpec>(restore.clone()).unwrap();
    assert_eq!(decoded.queue_policy, QueueRestorePolicy::Restore);
    let mut legacy_discard = restore.clone();
    legacy_discard["discard_queued_prompts"] = json!(true);
    assert_eq!(
        serde_json::from_value::<CheckpointRestoreSpec>(legacy_discard)
            .unwrap()
            .queue_policy,
        QueueRestorePolicy::Discard
    );
    let deferred = CheckpointRestoreSpec {
        report_root: None,
        queue_policy: QueueRestorePolicy::Defer,
        ..decoded
    };
    assert_eq!(
        serde_json::from_value::<CheckpointRestoreSpec>(serde_json::to_value(&deferred).unwrap())
            .unwrap(),
        deferred
    );
    let mut missing_flag = restore.clone();
    missing_flag
        .as_object_mut()
        .unwrap()
        .remove("discard_queued_prompts");
    assert!(serde_json::from_value::<CheckpointRestoreSpec>(missing_flag).is_err());
    let mut retired_root = restore;
    retired_root
        .as_object_mut()
        .unwrap()
        .insert("worker_root".into(), json!("/legacy"));
    assert!(serde_json::from_value::<CheckpointRestoreSpec>(retired_root).is_err());
}

#[test]
fn checkpoint_export_wire_uses_relay_root_and_rejects_retired_worker_root() {
    let temp = tempfile::tempdir().unwrap();
    let (spec, _) = fixture(temp.path());
    let mut value = serde_json::to_value(&spec).unwrap();
    assert_eq!(
        value["protocol_version"],
        CHECKPOINT_EXPORT_PROTOCOL_VERSION
    );
    assert!(value.get("relay_root").is_some());
    assert!(value.get("worker_root").is_none());

    let mut unversioned = value.clone();
    unversioned
        .as_object_mut()
        .unwrap()
        .remove("protocol_version");
    assert!(serde_json::from_value::<CheckpointExportSpec>(unversioned).is_err());

    value
        .as_object_mut()
        .unwrap()
        .insert("worker_root".into(), json!("/legacy"));
    assert!(serde_json::from_value::<CheckpointExportSpec>(value).is_err());
}

#[test]
fn checkpoint_export_rejects_an_unsupported_protocol_before_interpreting_paths() {
    let temp = tempfile::tempdir().unwrap();
    let (mut spec, _) = fixture(temp.path());
    spec.protocol_version = CHECKPOINT_EXPORT_PROTOCOL_VERSION + 1;
    spec.relay_root = PathBuf::from("relative/worker");

    let error = export_checkpoint(&spec).unwrap_err();

    assert_eq!(
        error.to_string(),
        "unsupported checkpoint export protocol version 3; worker supports 2"
    );
}

// Hard-won: suspending before the first prompt lost the pending harness handoff.
#[test]
fn checkpoint_round_trips_the_latched_materialized_session() {
    let temp = tempfile::tempdir().unwrap();
    let (mut spec, _) = fixture(temp.path());
    spec.canonical_session.event_frontier = 9;
    spec.canonical_session.transcript[0].position = 7;
    let pending = "hidden note: 支持\n".repeat(5_000);
    spec.canonical_session.pending_prompt_context = Some(pending.clone());

    let target = export_checkpoint(&spec).unwrap();
    assert_eq!(target.event_frontier, 9);
    assert_eq!(
        read_checkpoint_session(&spec.output_path).unwrap(),
        spec.canonical_session
    );
    assert_eq!(
        read_archive_verified(&spec.output_path)
            .unwrap()
            .manifest
            .schema_version,
        crate::archive::ARCHIVE_SCHEMA_VERSION_PROMPT_CONTEXT
    );
    for (native, policy) in [
        (true, QueueRestorePolicy::Restore),
        (true, QueueRestorePolicy::Discard),
        (true, QueueRestorePolicy::Defer),
        (false, QueueRestorePolicy::Restore),
        (false, QueueRestorePolicy::Discard),
        (false, QueueRestorePolicy::Defer),
    ] {
        let relay_root = temp
            .path()
            .join(format!("context-relay-{native}-{policy:?}"));
        restore_checkpoint(
            &CheckpointRestoreSpec {
                report_root: None,
                archive_path: spec.output_path.clone(),
                workspace_root: spec.workspace_root.clone(),
                relay_root: relay_root.clone(),
                harness_home: temp
                    .path()
                    .join(format!("context-harness-{native}-{policy:?}")),
                restore_repositories: false,
                restore_native: native,
                queue_policy: policy,
                primary_repository_root: None,
            },
            &SystemGit,
        )
        .unwrap();
        let seed = restored_seed(&relay_root);
        assert_eq!(
            seed.pending_prompt_context.as_deref(),
            Some(pending.as_str())
        );
        assert_eq!(
            seed.queued_prompts.is_empty(),
            policy != QueueRestorePolicy::Restore
        );
    }
}

fn restore_into(temp: &Path, spec: &CheckpointExportSpec, discard_queued_prompts: bool) -> PathBuf {
    let relay_root = temp.join(format!("restored-relay-{discard_queued_prompts}"));
    restore_checkpoint(
        &CheckpointRestoreSpec {
            report_root: None,
            archive_path: spec.output_path.clone(),
            workspace_root: spec.workspace_root.clone(),
            relay_root: relay_root.clone(),
            harness_home: temp.join("restored-harness"),
            restore_repositories: false,
            restore_native: false,
            queue_policy: if discard_queued_prompts {
                QueueRestorePolicy::Discard
            } else {
                QueueRestorePolicy::Restore
            },
            primary_repository_root: None,
        },
        &SystemGit,
    )
    .unwrap();
    relay_root
}

fn restored_seed(relay_root: &Path) -> mj_core::relay::RestoredRelaySeed {
    serde_json::from_slice(&fs::read(mj_core::relay::restored_relay_seed_path(relay_root)).unwrap())
        .unwrap()
}

/// I1-6: a same-harness resume kept the conversation but not the model the
/// session had selected, because the relay seed carried no configuration.
// Hard-won: a78a57a9: native resume silently replaced the accepted Claude model and effort with harness defaults.
#[test]
fn a_native_restore_seeds_the_accepted_model_and_effort_and_a_text_handoff_does_not() {
    let temp = tempfile::tempdir().unwrap();
    let (mut spec, _) = fixture(temp.path());
    let configuration = &mut spec.canonical_session.session.configuration.values;
    configuration.insert("model".into(), serde_json::json!("opus[1m]"));
    configuration.insert("effort".into(), serde_json::json!("high"));
    configuration.insert("mode".into(), serde_json::json!("plan"));
    export_checkpoint(&spec).unwrap();

    let seed_for = |restore_native: bool| {
        let relay_root = temp.path().join(format!("seeded-relay-{restore_native}"));
        restore_checkpoint(
            &CheckpointRestoreSpec {
                report_root: None,
                archive_path: spec.output_path.clone(),
                workspace_root: spec.workspace_root.clone(),
                relay_root: relay_root.clone(),
                harness_home: temp.path().join(format!("seeded-harness-{restore_native}")),
                restore_repositories: false,
                restore_native,
                queue_policy: QueueRestorePolicy::Restore,
                primary_repository_root: None,
            },
            &SystemGit,
        )
        .unwrap();
        restored_seed(&relay_root).accepted_config
    };

    assert_eq!(
        seed_for(true),
        [
            ("effort".to_owned(), "high".to_owned()),
            ("model".to_owned(), "opus[1m]".to_owned()),
        ]
        .into_iter()
        .collect(),
    );
    assert!(seed_for(false).is_empty());
}

/// X-6: the projection stores each selector under the harness's own option
/// id. Codex's effort option is `reasoning_effort`, so a seed that read only
/// the key `effort` lost the effort across suspend and resume while the model
/// (id `model`) survived.
// Hard-won: 0b5375dc: Codex resume read only the generic effort key and lost its reasoning_effort selection.
#[test]
fn a_native_restore_seeds_effort_stored_under_the_harness_option_id() {
    let temp = tempfile::tempdir().unwrap();
    let (mut spec, _) = fixture(temp.path());
    let configuration = &mut spec.canonical_session.session.configuration.values;
    configuration.insert("model".into(), serde_json::json!("gpt-5.6-luna"));
    configuration.insert("reasoning_effort".into(), serde_json::json!("low"));
    export_checkpoint(&spec).unwrap();
    let relay_root = temp.path().join("option-id-relay");
    restore_checkpoint(
        &CheckpointRestoreSpec {
            report_root: None,
            archive_path: spec.output_path.clone(),
            workspace_root: spec.workspace_root.clone(),
            relay_root: relay_root.clone(),
            harness_home: temp.path().join("option-id-harness"),
            restore_repositories: false,
            restore_native: true,
            queue_policy: QueueRestorePolicy::Restore,
            primary_repository_root: None,
        },
        &SystemGit,
    )
    .unwrap();
    assert_eq!(
        restored_seed(&relay_root).accepted_config,
        [
            ("effort".to_owned(), "low".to_owned()),
            ("model".to_owned(), "gpt-5.6-luna".to_owned()),
        ]
        .into_iter()
        .collect(),
    );
}

/// I2-7: an archive carries no relay journal, so the worker restored from a
/// session suspended before any prompt could not tell its native session was
/// never used, and refused to replace it when the harness had no record of
/// it. The seed now says whether the native session the restore continues
/// ever received a prompt. `/clear` starts a new native session, so only the
/// conversation after the newest context boundary counts.
// Hard-won: 0bb9439b: a never-prompted Codex thread was marked used and refused on resume.
#[test]
fn a_native_restore_says_whether_the_continued_session_ever_received_a_prompt() {
    let temp = tempfile::tempdir().unwrap();
    let (base, _) = fixture(temp.path());
    let boundary = CanonicalTranscriptItem {
        stable_id: format!("{}clear-1", mj_core::archive::CONTEXT_BOUNDARY_PREFIX),
        position: 2,
        latest_content_event_ordinal: None,
        created_at_ms: 2,
        last_changed_at_ms: 2,
        body: CanonicalTranscriptBody::System {
            text: "Context cleared — a new conversation starts here.".into(),
        },
    };
    let unused_after_restore =
        |name: &str, transcript: Vec<CanonicalTranscriptItem>, restore_native: bool| {
            let mut spec = base.clone();
            spec.canonical_session.transcript = transcript;
            spec.canonical_session.event_frontier = 2;
            spec.output_path = spec.relay_root.join(format!("{name}.hel.zip"));
            export_checkpoint(&spec).unwrap();
            let relay_root = temp.path().join(format!("relay-{name}"));
            restore_checkpoint(
                &CheckpointRestoreSpec {
                    report_root: None,
                    archive_path: spec.output_path.clone(),
                    workspace_root: spec.workspace_root.clone(),
                    relay_root: relay_root.clone(),
                    harness_home: temp.path().join(format!("harness-{name}")),
                    restore_repositories: false,
                    restore_native,
                    queue_policy: QueueRestorePolicy::Restore,
                    primary_repository_root: None,
                },
                &SystemGit,
            )
            .unwrap();
            restored_seed(&relay_root).native_session_unused
        };
    // Hard-won: 806b123: an adopted used conversation looked unused without its old transcript.
    let adoption = CanonicalTranscriptItem {
        stable_id: mj_core::transcript::ADOPTION_HISTORY_UNAVAILABLE_ITEM_ID.into(),
        position: 1,
        latest_content_event_ordinal: None,
        created_at_ms: 1,
        last_changed_at_ms: 1,
        body: CanonicalTranscriptBody::System {
            text: "Earlier transcript unavailable".into(),
        },
    };
    assert!(!unused_after_restore(
        "adopted",
        vec![adoption.clone()],
        true
    ));
    assert!(unused_after_restore(
        "adopted-cleared",
        vec![adoption.clone(), boundary.clone()],
        true
    ));
    let prompt = base.canonical_session.transcript[0].clone();

    assert!(unused_after_restore("never-prompted", Vec::new(), true));
    assert!(
        !unused_after_restore("prompted", vec![prompt.clone()], true),
        "a prompted session keeps its imported identity protected"
    );
    assert!(unused_after_restore(
        "cleared",
        vec![prompt.clone(), boundary.clone()],
        true
    ));
    assert!(
        !unused_after_restore("text-handoff", Vec::new(), false),
        "a restore that does not continue the native session says nothing about it"
    );
    let mut missing_native = base;
    missing_native.canonical_session.transcript = vec![adoption];
    fs::remove_file(
        missing_native
            .harness_home
            .join(format!("sessions/2026/08/09/rollout-{NATIVE}.jsonl")),
    )
    .unwrap();
    let error = export_checkpoint(&missing_native).unwrap_err();
    assert!(
        format!("{error:#}").contains("no session artifacts found"),
        "{error:#}"
    );
}

#[test]
fn restore_seeds_the_relay_frontier_and_can_discard_queued_prompts() {
    let temp = tempfile::tempdir().unwrap();
    let (mut spec, _) = fixture(temp.path());
    let steering = mj_core::archive::CanonicalUncertainSteering {
        command_id: "steer-first".into(),
        active_prompt_id: "prompt-first".into(),
        queued_prompt_id: spec.canonical_session.queued_prompts[0].command_id.clone(),
        message: Some("connection lost".into()),
    };
    spec.canonical_session.uncertain_steering = Some(steering.clone());
    spec.canonical_session.mailbox = Some(mj_core::archive::CanonicalMailbox {
        quota_input: mj_core::archive::CanonicalQuotaInput {
            pending: vec![json!({"type":"text", "text":"retained"})],
            ..Default::default()
        },
        ..Default::default()
    });
    export_checkpoint(&spec).unwrap();

    assert_eq!(
        read_archive_verified(&spec.output_path)
            .unwrap()
            .manifest
            .schema_version,
        crate::archive::ARCHIVE_SCHEMA_VERSION_UNCERTAIN_STEERING
    );
    let mismatched = temp.path().join("uncertain-schema-17.zip");
    copy_archive_with_schema(
        &spec.output_path,
        &mismatched,
        crate::archive::ARCHIVE_SCHEMA_VERSION_QUOTA_INPUT,
    );
    assert!(
        format!("{:#}", read_archive_verified(&mismatched).unwrap_err())
            .contains("uncertain steering requires archive schema")
    );
    let mut legacy = spec.canonical_session.clone();
    legacy.uncertain_steering = None;
    let missing = temp.path().join("uncertain-missing.zip");
    copy_archive_with_canonical_session(&spec.output_path, &missing, &legacy);
    assert!(
        format!("{:#}", read_archive_verified(&missing).unwrap_err())
            .contains("requires uncertain steering")
    );
    let legacy_archive = temp.path().join("legacy-17.zip");
    copy_archive_with_schema(
        &missing,
        &legacy_archive,
        crate::archive::ARCHIVE_SCHEMA_VERSION_QUOTA_INPUT,
    );
    let legacy_root = temp.path().join("legacy-relay");
    restore_checkpoint(
        &CheckpointRestoreSpec {
            report_root: None,
            archive_path: legacy_archive,
            workspace_root: spec.workspace_root.clone(),
            relay_root: legacy_root.clone(),
            harness_home: temp.path().join("legacy-harness"),
            restore_repositories: false,
            restore_native: false,
            queue_policy: QueueRestorePolicy::Restore,
            primary_repository_root: None,
        },
        &SystemGit,
    )
    .unwrap();
    assert!(restored_seed(&legacy_root).uncertain_steering.is_none());

    let kept = restored_seed(&restore_into(temp.path(), &spec, false));
    assert_eq!(kept.event_frontier, spec.canonical_session.event_frontier);
    assert_eq!(
        kept.event_frontier_digest,
        spec.canonical_session.event_frontier_digest
    );
    assert_eq!(kept.queued_prompts, spec.canonical_session.queued_prompts);

    assert_eq!(kept.uncertain_steering, Some(steering.clone()));
    let deferred =
        relay_seed_for_restore(&spec.canonical_session, true, QueueRestorePolicy::Defer).unwrap();
    assert_eq!(deferred.uncertain_steering, Some(steering));
    assert_eq!(deferred.queued_prompts.len(), 1);

    let relay_root = restore_into(temp.path(), &spec, true);
    let discarded = restored_seed(&relay_root);
    assert_eq!(
        discarded.event_frontier,
        spec.canonical_session.event_frontier
    );
    assert!(discarded.queued_prompts.is_empty());
    assert!(discarded.uncertain_steering.is_none());
    assert!(!relay_root.join("events.jsonl").exists());
}

fn image_checkpoint_fixture(
    temp: &Path,
) -> (
    CheckpointExportSpec,
    mj_core::attachment::AttachmentRef,
    Vec<u8>,
    PathBuf,
) {
    let (mut spec, _) = fixture(temp);
    let bytes = base64::engine::general_purpose::STANDARD
            .decode("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP4z8DwHwAFgAI/yZmaPdoAAAAASUVORK5CYII=")
            .unwrap();
    let reference =
        mj_core::attachment::AttachmentRef::new(&bytes, "image/png".into(), 1, 1).unwrap();
    let store = mj_core::attachment::AttachmentStore::worker(&spec.relay_root);
    store.install(&reference, &bytes).unwrap();
    let image_block = serde_json::to_value(reference.content_block()).unwrap();
    spec.canonical_session.queued_prompts[0].content = vec![image_block; 10];
    export_checkpoint(&spec).unwrap();
    assert_eq!(
        read_archive_verified(&spec.output_path)
            .unwrap()
            .manifest
            .schema_version,
        crate::archive::ARCHIVE_SCHEMA_VERSION_ATTACHMENTS
    );

    let restored_relay = temp.join("restored-image-relay");
    restore_checkpoint(
        &CheckpointRestoreSpec {
            report_root: None,
            archive_path: spec.output_path.clone(),
            workspace_root: spec.workspace_root.clone(),
            relay_root: restored_relay.clone(),
            harness_home: temp.join("restored-image-harness"),
            restore_repositories: false,
            restore_native: false,
            queue_policy: QueueRestorePolicy::Restore,
            primary_repository_root: None,
        },
        &SystemGit,
    )
    .unwrap();

    (spec, reference, bytes, restored_relay)
}

#[test]
fn checkpoint_round_trips_ten_image_references_and_restores_the_blob() {
    let temp = tempfile::tempdir().unwrap();
    let (spec, reference, bytes, restored_relay) = image_checkpoint_fixture(temp.path());
    let seed = restored_seed(&restored_relay);

    assert_eq!(
        seed.queued_prompts[0].content,
        spec.canonical_session.queued_prompts[0].content
    );
    let mut blocks: Vec<agent_client_protocol::v1::schema::ContentBlock> = seed.queued_prompts[0]
        .content
        .iter()
        .cloned()
        .map(serde_json::from_value)
        .collect::<std::result::Result<_, _>>()
        .unwrap();
    assert_eq!(
        mj_core::attachment::references(&blocks).unwrap(),
        vec![reference.clone(); 10]
    );

    mj_core::attachment::AttachmentStore::worker(&restored_relay)
        .resolve(&mut blocks)
        .unwrap();
    for block in blocks {
        let agent_client_protocol::v1::schema::ContentBlock::Image(image) = block else {
            panic!("checkpoint image queue contained a non-image block");
        };
        assert!(image.uri.is_none());
        assert_eq!(
            base64::engine::general_purpose::STANDARD
                .decode(image.data)
                .unwrap(),
            bytes
        );
    }
}

#[test]
fn restored_image_resolution_rejects_missing_and_corrupt_blobs() {
    let temp = tempfile::tempdir().unwrap();
    let (_, reference, bytes, restored_relay) = image_checkpoint_fixture(temp.path());
    let store = mj_core::attachment::AttachmentStore::worker(&restored_relay);
    let attachment_path = store.root().join(&reference.sha256);
    let queued = restored_seed(&restored_relay).queued_prompts[0]
        .content
        .clone();
    let mut blocks: Vec<agent_client_protocol::v1::schema::ContentBlock> = queued
        .iter()
        .cloned()
        .map(serde_json::from_value)
        .collect::<std::result::Result<_, _>>()
        .unwrap();

    fs::remove_file(&attachment_path).unwrap();
    assert!(store.resolve(&mut blocks).is_err());

    let mut corrupt = bytes;
    corrupt[0] ^= 1;
    fs::write(&attachment_path, corrupt).unwrap();
    assert!(store.resolve(&mut blocks).is_err());
}

/// The relay seed must stay proportional to the queue, never to the
/// conversation: a long session used to write its whole transcript into the
/// target's relay root for three fields nobody else read.
// Hard-won: a3aa9745: restore wrote a 47 MB canonical transcript although relay startup consumed only a few fields.
#[test]
fn the_relay_seed_does_not_grow_with_the_transcript() {
    let temp = tempfile::tempdir().unwrap();
    let (mut spec, _) = fixture(temp.path());
    let item = spec.canonical_session.transcript[0].clone();
    spec.canonical_session.transcript = (1..=20_000_u64)
        .map(|position| CanonicalTranscriptItem {
            stable_id: format!("user-{position}"),
            position,
            body: CanonicalTranscriptBody::User {
                content: vec![json!({"type": "text", "text": "x".repeat(256)})],
            },
            ..item.clone()
        })
        .collect();
    spec.canonical_session.event_frontier = 20_000;
    export_checkpoint(&spec).unwrap();

    let relay_root = restore_into(temp.path(), &spec, false);
    let seed = fs::metadata(mj_core::relay::restored_relay_seed_path(&relay_root))
        .unwrap()
        .len();

    assert!(
        seed < 4096,
        "the relay seed embedded the transcript: {seed} bytes"
    );
    assert_eq!(
        restored_seed(&relay_root).queued_prompts,
        spec.canonical_session.queued_prompts
    );
}

/// A restore seeds a relay that has none of its own state yet. Existing
/// state means the previous worker was never fully torn down, and the seed
/// would silently lose to it.
// Hard-won: 2e7f5ec9: a leaked worker snapshot could overwrite the restored relay seed and make resume fail.
#[test]
fn restore_refuses_a_relay_root_that_already_holds_relay_state() {
    let temp = tempfile::tempdir().unwrap();
    let (spec, _) = fixture(temp.path());
    export_checkpoint(&spec).unwrap();
    let relay_root = temp.path().join("occupied-relay");
    fs::create_dir_all(&relay_root).unwrap();
    fs::write(
        relay_root.join(mj_core::relay::RELAY_STATE_FILE),
        b"{\"format_version\":1}",
    )
    .unwrap();

    let error = restore_checkpoint(
        &CheckpointRestoreSpec {
            report_root: None,
            archive_path: spec.output_path.clone(),
            workspace_root: spec.workspace_root.clone(),
            relay_root: relay_root.clone(),
            harness_home: temp.path().join("restored-harness"),
            restore_repositories: false,
            restore_native: false,
            queue_policy: QueueRestorePolicy::Restore,
            primary_repository_root: None,
        },
        &SystemGit,
    )
    .unwrap_err();

    assert!(
        format!("{error:#}").contains("relay state already present"),
        "{error:#}"
    );
    assert!(!mj_core::relay::restored_relay_seed_path(&relay_root).exists());
}

/// `Path::exists` follows links, so a *dangling* symlink at the seed path
/// reads as "no file here" and used to send the write to the link target.
// Hard-won: 37432b73: private restore followed a dangling symlink instead of refusing its target.
#[cfg(unix)]
#[test]
fn restore_refuses_to_seed_the_relay_through_a_dangling_symlink() {
    let temp = tempfile::tempdir().unwrap();
    let (spec, _) = fixture(temp.path());
    export_checkpoint(&spec).unwrap();
    let relay_root = temp.path().join("symlinked-relay");
    fs::create_dir_all(&relay_root).unwrap();
    let outside = temp.path().join("outside/seed.json");
    fs::create_dir_all(outside.parent().unwrap()).unwrap();
    std::os::unix::fs::symlink(
        &outside,
        relay_root.join(mj_core::relay::RESTORED_RELAY_SEED_FILE),
    )
    .unwrap();

    let error = restore_checkpoint(
        &CheckpointRestoreSpec {
            report_root: None,
            archive_path: spec.output_path.clone(),
            workspace_root: spec.workspace_root.clone(),
            relay_root,
            harness_home: temp.path().join("restored-harness"),
            restore_repositories: false,
            restore_native: false,
            queue_policy: QueueRestorePolicy::Restore,
            primary_repository_root: None,
        },
        &SystemGit,
    )
    .unwrap_err();

    assert!(format!("{error:#}").contains("symlink"), "{error:#}");
    assert!(
        !outside.exists(),
        "the relay seed was written through the symlink"
    );
}

// Hard-won: 37432b73: private restore wrote through a symlinked ancestor into an unintended path.
#[cfg(unix)]
#[test]
fn restore_refuses_a_native_artifact_under_a_symlinked_directory() {
    let temp = tempfile::tempdir().unwrap();
    let (spec, _) = fixture(temp.path());
    export_checkpoint(&spec).unwrap();
    let harness_home = temp.path().join("symlinked-harness");
    fs::create_dir_all(&harness_home).unwrap();
    let outside = temp.path().join("outside-sessions");
    fs::create_dir_all(&outside).unwrap();
    std::os::unix::fs::symlink(&outside, harness_home.join("sessions")).unwrap();

    let error = restore_checkpoint(
        &CheckpointRestoreSpec {
            report_root: None,
            archive_path: spec.output_path.clone(),
            workspace_root: spec.workspace_root.clone(),
            relay_root: temp.path().join("symlinked-native-relay"),
            harness_home,
            restore_repositories: false,
            restore_native: true,
            queue_policy: QueueRestorePolicy::Restore,
            primary_repository_root: None,
        },
        &SystemGit,
    )
    .unwrap_err();

    assert!(
        format!("{error:#}").contains("traverses a symlink"),
        "{error:#}"
    );
    assert!(
        fs::read_dir(&outside).unwrap().next().is_none(),
        "the restore wrote through the symlinked directory"
    );
}

#[test]
fn restore_writes_native_artifacts_privately_under_the_harness_home() {
    let temp = tempfile::tempdir().unwrap();
    let (spec, _) = fixture(temp.path());
    let child_relative = PathBuf::from("sessions/2026/08/09/rollout-child.jsonl");
    write_modern_rollout(
        &spec.harness_home.join(&child_relative),
        OTHER_NATIVE,
        NATIVE,
    );
    export_checkpoint(&spec).unwrap();
    let archive = read_archive_verified(&spec.output_path).unwrap();
    assert_eq!(archive.canonical_session().unwrap(), spec.canonical_session);
    assert_eq!(
        archive
            .manifest
            .payloads
            .iter()
            .filter_map(|payload| match &payload.role {
                PayloadRole::NativeArtifact { relative_path } => Some(relative_path.clone()),
                _ => None,
            })
            .collect::<Vec<_>>(),
        vec![PathBuf::from(format!(
            "sessions/2026/08/09/rollout-{NATIVE}.jsonl"
        ))]
    );
    let harness_home = temp.path().join("restored-native-harness");

    restore_checkpoint(
        &CheckpointRestoreSpec {
            report_root: None,
            archive_path: spec.output_path.clone(),
            workspace_root: spec.workspace_root.clone(),
            relay_root: temp.path().join("restored-native-relay"),
            harness_home: harness_home.clone(),
            restore_repositories: false,
            restore_native: true,
            queue_policy: QueueRestorePolicy::Restore,
            primary_repository_root: None,
        },
        &SystemGit,
    )
    .unwrap();

    let restored = harness_home.join(format!("sessions/2026/08/09/rollout-{NATIVE}.jsonl"));
    assert_eq!(fs::read(&restored).unwrap(), b"native");
    assert!(!harness_home.join(child_relative).exists());
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        assert_eq!(
            fs::metadata(&restored).unwrap().permissions().mode() & 0o077,
            0,
            "restored native artifact is group- or world-accessible"
        );
    }
}

#[test]
fn incompatible_schema_is_rejected_before_restore_mutates_target() {
    let temp = tempfile::tempdir().unwrap();
    let (spec, _) = fixture(temp.path());
    export_checkpoint(&spec).unwrap();
    let readme = spec.workspace_root.join("app/README.md");
    let before = fs::read(&readme).unwrap();

    for schema_version in [
        1,
        crate::archive::ARCHIVE_SCHEMA_VERSION + 1,
        crate::archive::ARCHIVE_SCHEMA_VERSION_UNCERTAIN_STEERING + 1,
    ] {
        let incompatible = temp
            .path()
            .join(format!("incompatible-{schema_version}.hel.zip"));
        copy_archive_with_schema(&spec.output_path, &incompatible, schema_version);
        let relay_root = temp.path().join(format!("relay-{schema_version}"));
        let error = restore_checkpoint(
            &CheckpointRestoreSpec {
                report_root: None,
                archive_path: incompatible,
                workspace_root: spec.workspace_root.clone(),
                relay_root: relay_root.clone(),
                harness_home: temp.path().join("restored-harness"),
                restore_repositories: true,
                restore_native: true,
                queue_policy: QueueRestorePolicy::Restore,
                primary_repository_root: None,
            },
            &SystemGit,
        )
        .unwrap_err();

        assert!(
            format!("{error:#}").contains("incompatible Mjolnir archive schema"),
            "{error:#}"
        );
        assert_eq!(fs::read(&readme).unwrap(), before);
        assert!(!relay_root.exists());
    }
}

#[test]
fn non_idle_canonical_session_is_rejected_before_restore_mutates_target() {
    let temp = tempfile::tempdir().unwrap();
    let (spec, _) = fixture(temp.path());
    export_checkpoint(&spec).unwrap();
    let mut invalid = spec.canonical_session.clone();
    invalid.session.execution = CanonicalExecutionState::Running { started_at_ms: 3 };

    assert_canonical_restore_rejected_before_mutation(
        &spec,
        &temp.path().join("non-idle.hel.zip"),
        &invalid,
        "not idle at the checkpoint barrier",
    );
}

#[test]
fn invalid_frontier_digest_is_rejected_before_restore_mutates_target() {
    let temp = tempfile::tempdir().unwrap();
    let (spec, _) = fixture(temp.path());
    export_checkpoint(&spec).unwrap();
    let mut invalid = spec.canonical_session.clone();
    invalid.event_frontier_digest = "A".repeat(64);

    assert_canonical_restore_rejected_before_mutation(
        &spec,
        &temp.path().join("invalid-digest.hel.zip"),
        &invalid,
        "64 lowercase hexadecimal characters",
    );
}

#[test]
fn unrestorable_queue_is_rejected_before_restore_mutates_target() {
    let temp = tempfile::tempdir().unwrap();
    let (spec, _) = fixture(temp.path());
    export_checkpoint(&spec).unwrap();

    let mut empty = spec.canonical_session.clone();
    empty.queued_prompts[0].content.clear();
    assert_canonical_restore_rejected_before_mutation(
        &spec,
        &temp.path().join("empty-prompt.hel.zip"),
        &empty,
        "has no content",
    );

    let mut malformed = spec.canonical_session.clone();
    malformed.queued_prompts[0].content = vec![json!({"type": "not_an_acp_block"})];
    assert_canonical_restore_rejected_before_mutation(
        &spec,
        &temp.path().join("malformed-prompt.hel.zip"),
        &malformed,
        "has invalid ACP content block 0",
    );
}

#[test]
fn parallel_repository_collection_preserves_manifest_order() {
    let temp = tempfile::tempdir().unwrap();
    let (mut spec, _) = fixture(temp.path());
    git(&spec.workspace_root, &["clone", "-q", "app", "worker"]);
    let worker = spec.workspace_root.join("worker");
    let base = git(&worker, &["rev-parse", "HEAD"]);
    spec.repositories.push(CheckpointRepositorySpec {
        id: "worker".into(),
        relative_destination: "worker".into(),
        capture: CheckpointRepositoryCapture::DeltaFrom { base_commit: base },
        origin_override: None,
    });

    export_checkpoint(&spec).unwrap();
    let verified = read_archive_verified(&spec.output_path).unwrap();
    let repository_ids = verified
        .manifest
        .repositories
        .iter()
        .map(|repository| repository.metadata.id.as_str())
        .collect::<Vec<_>>();
    assert_eq!(repository_ids, ["app", "worker"]);
}

/// A child's report files sit beside the repositories, outside all of them, so
/// no repository capture sees them. The checkpoint carries them itself and puts
/// them back even when the harness history is not restored.
// Hard-won: b63fedbf31: a report named config.json blocked Move during checkpoint export.
#[test]
fn checkpoint_carries_subagent_reports_and_restores_them_beside_the_repositories() {
    for explicit in [false, true] {
        let temp = tempfile::tempdir().unwrap();
        let (mut spec, _) = fixture(temp.path());
        let relative_root = if explicit {
            Path::new("app").join(mj_core::subagent::PROJECT_REPORT_ROOT_DIR)
        } else {
            PathBuf::from(mj_core::subagent::REPORT_ROOT_DIR)
        };
        let reports = spec.workspace_root.join(&relative_root).join("child-1");
        if explicit {
            // Bare projects exclude this internal root when preparing reports.
            fs::OpenOptions::new()
                .append(true)
                .open(spec.workspace_root.join("app/.git/info/exclude"))
                .unwrap()
                .write_all(b"\n/.mj/agents/\n")
                .unwrap();
            spec.report_directories = Some(vec![reports.clone()]);
            let unrelated = spec
                .workspace_root
                .join(&relative_root)
                .join("another-parents-child");
            fs::create_dir_all(&unrelated).unwrap();
            fs::write(unrelated.join("private.md"), b"another parent's report").unwrap();
        }
        fs::create_dir_all(reports.join("logs")).unwrap();
        fs::write(reports.join("findings.md"), b"full findings").unwrap();
        fs::write(reports.join("logs/test.log"), b"test output").unwrap();
        fs::create_dir_all(reports.join("L4-flow")).unwrap();
        fs::write(reports.join("L4-flow/config.json"), b"{\"flow\":4}").unwrap();
        export_checkpoint(&spec).unwrap();
        assert_eq!(
            read_archive_verified(&spec.output_path)
                .unwrap()
                .manifest
                .schema_version,
            crate::archive::ARCHIVE_SCHEMA_VERSION_AGENT_REPORTS
        );

        let restored_workspace = temp.path().join("restored-workspace");
        fs::create_dir_all(&restored_workspace).unwrap();
        // A file already on the target is newer than the archive's copy.
        let kept = restored_workspace
            .join(&relative_root)
            .join("child-1/findings.md");
        fs::create_dir_all(kept.parent().unwrap()).unwrap();
        fs::write(&kept, b"newer findings").unwrap();
        restore_checkpoint(
            &CheckpointRestoreSpec {
                report_root: explicit.then(|| restored_workspace.join(&relative_root)),
                archive_path: spec.output_path.clone(),
                workspace_root: restored_workspace.clone(),
                relay_root: temp.path().join("restored-report-relay"),
                harness_home: temp.path().join("restored-report-harness"),
                restore_repositories: false,
                restore_native: false,
                queue_policy: QueueRestorePolicy::Restore,
                primary_repository_root: None,
            },
            &SystemGit,
        )
        .unwrap();
        assert!(
            !restored_workspace
                .join(&relative_root)
                .join("another-parents-child")
                .exists()
        );
        let restored = restored_workspace.join(&relative_root).join("child-1");
        assert_eq!(
            fs::read(restored.join("logs/test.log")).unwrap(),
            b"test output"
        );
        assert_eq!(
            fs::read(restored.join("findings.md")).unwrap(),
            b"newer findings"
        );
        assert_eq!(
            fs::read(restored.join("L4-flow/config.json")).unwrap(),
            b"{\"flow\":4}"
        );

        #[cfg(unix)]
        if explicit {
            let unsafe_workspace = temp.path().join("unsafe-workspace");
            let outside = temp.path().join("outside");
            fs::create_dir_all(unsafe_workspace.join("app")).unwrap();
            fs::create_dir_all(&outside).unwrap();
            std::os::unix::fs::symlink(&outside, unsafe_workspace.join("app/.mj")).unwrap();
            let error = restore_checkpoint(
                &CheckpointRestoreSpec {
                    archive_path: spec.output_path.clone(),
                    report_root: Some(unsafe_workspace.join(&relative_root)),
                    workspace_root: unsafe_workspace,
                    relay_root: temp.path().join("unsafe-relay"),
                    harness_home: temp.path().join("unsafe-harness"),
                    restore_repositories: false,
                    restore_native: false,
                    queue_policy: QueueRestorePolicy::Restore,
                    primary_repository_root: None,
                },
                &SystemGit,
            )
            .unwrap_err();
            assert!(format!("{error:#}").contains("symlink"));
            assert_eq!(fs::read_dir(&outside).unwrap().count(), 0);
        }

        // A child sees exactly the same workspace, but its own launch identity
        // prevents it from archiving the parent's (and siblings') reports.
        fs::write(
            spec.relay_root.join("launch.json"),
            br#"{"handback_tool":true}"#,
        )
        .unwrap();
        let mut child = spec.clone();
        // Explicit parent-owned report paths do not belong to the child.
        child.report_directories = None;
        child.output_path = spec.relay_root.join("child.zip");
        export_checkpoint(&child).unwrap();
        let child_archive = read_archive_verified(&child.output_path).unwrap();
        assert!(child_archive.manifest.payloads.iter().all(|artifact| {
            !matches!(&artifact.role, PayloadRole::NativeArtifact { relative_path }
            if relative_path.starts_with(mj_core::subagent::ARCHIVE_REPORT_DIR))
        }));
    }
}

#[test]
fn subagent_reports_past_the_limit_keep_the_newest_files() {
    let temp = tempfile::tempdir().unwrap();
    assert!(
        super::capture::collect_subagent_reports(temp.path(), None)
            .unwrap()
            .0
            .is_empty(),
        "no report directory, nothing to carry"
    );
    let reports = temp
        .path()
        .join(mj_core::subagent::REPORT_ROOT_DIR)
        .join("c");
    fs::create_dir_all(&reports).unwrap();
    let half = (mj_core::subagent::MAX_CHECKPOINT_REPORT_BYTES / 2 + 1) as usize;
    let old = reports.join("old.log");
    fs::write(&old, vec![b'o'; half]).unwrap();
    File::options()
        .write(true)
        .open(&old)
        .unwrap()
        .set_modified(SystemTime::UNIX_EPOCH + std::time::Duration::from_secs(1))
        .unwrap();
    fs::write(reports.join("new.log"), vec![b'n'; half]).unwrap();
    #[cfg(unix)]
    std::os::unix::fs::symlink(&old, reports.join("link.log")).unwrap();
    let (artifacts, omitted) = super::capture::collect_subagent_reports(temp.path(), None).unwrap();
    assert_eq!(omitted.files, 1);
    assert_eq!(omitted.bytes, half as u64);
    assert_eq!(omitted.largest_directories[0].child_id, "c");
    assert_eq!(omitted.largest_directories[0].bytes, 2 * half as u64);
    let paths = artifacts
        .iter()
        .map(|artifact| artifact.relative_path.clone())
        .collect::<Vec<_>>();
    assert_eq!(
        paths,
        [Path::new(mj_core::subagent::ARCHIVE_REPORT_DIR).join("c/new.log")]
    );
}

#[test]
fn a_report_written_after_the_prestage_changes_the_source_fingerprint() {
    let temp = tempfile::tempdir().unwrap();
    let harness = temp.path().join("harness");
    let workspace = temp.path().join("workspace");
    fs::create_dir_all(&harness).unwrap();
    fs::create_dir_all(&workspace).unwrap();
    let before = super::capture::checkpoint_source_fingerprint(&harness, &workspace, None).unwrap();
    assert_eq!(
        before,
        super::capture::native_source_fingerprint(&harness).unwrap(),
        "without reports the fingerprint is the harness home's own"
    );
    let reports = workspace.join(mj_core::subagent::REPORT_ROOT_DIR).join("c");
    fs::create_dir_all(&reports).unwrap();
    fs::write(reports.join("r.md"), b"report").unwrap();
    assert_ne!(
        super::capture::checkpoint_source_fingerprint(&harness, &workspace, None).unwrap(),
        before
    );
    let directories = vec![workspace.join("project/.mj/agents/owned")];
    fs::create_dir_all(&directories[0]).unwrap();
    let selected =
        super::capture::checkpoint_source_fingerprint(&harness, &workspace, Some(&directories))
            .unwrap();
    fs::write(reports.join("unrelated.md"), b"another parent's report").unwrap();
    assert_eq!(
        super::capture::checkpoint_source_fingerprint(&harness, &workspace, Some(&directories))
            .unwrap(),
        selected
    );
    fs::write(directories[0].join("report.md"), b"our report").unwrap();
    assert_ne!(
        super::capture::checkpoint_source_fingerprint(&harness, &workspace, Some(&directories))
            .unwrap(),
        selected
    );
}

#[test]
fn captured_checkpoint_accepts_an_older_workers_json() {
    let captured: CapturedCheckpoint = serde_json::from_str(
        r#"{"stage_path":"stage","native_bytes":12,"repository_bytes":34,"reused_native":true}"#,
    )
    .unwrap();
    assert_eq!(
        captured.omitted_reports,
        CheckpointReportOmissions::default()
    );
    let temp = tempfile::tempdir().unwrap();
    let (spec, _) = fixture(temp.path());
    let json = serde_json::to_value(&spec).unwrap();
    assert!(json.get("report_directories").is_none());
    let decoded: CheckpointExportSpec = serde_json::from_value(json).unwrap();
    assert!(decoded.report_directories.is_none());
}

// Hard-won: move-a618a54a: a 1 GiB native-file cap made a quota Move of a long Claude session fail
#[test]
fn quota_move_streams_a_native_transcript_larger_than_one_gib() {
    use std::io::{Seek, SeekFrom};
    let started = std::time::Instant::now();
    let temp = tempfile::tempdir().unwrap();
    let (mut spec, _) = fixture(temp.path());
    spec.session.harness_kind = HarnessKind::Claude;
    let relative = PathBuf::from(format!("projects/old/{NATIVE}.jsonl"));
    let source = spec.harness_home.join(&relative);
    fs::create_dir_all(source.parent().unwrap()).unwrap();
    let mut file = File::create(&source).unwrap();
    file.set_len(1024 * 1024 * 1024 + 65537).unwrap();
    file.write_all(b"transcript start\n").unwrap();
    file.seek(SeekFrom::End(-16)).unwrap();
    file.write_all(b"transcript end!\n").unwrap();
    drop(file);
    export_checkpoint(&spec).unwrap();
    verify_archive_streaming(&spec.output_path).unwrap();
    let stage_path = spec.relay_root.join("large-native-stage");
    capture_checkpoint(
        &CheckpointCaptureSpec {
            protocol_version: CHECKPOINT_STAGING_PROTOCOL_VERSION,
            session: spec.session.clone(),
            target: spec.target.clone(),
            bundle: spec.bundle.clone(),
            relay_root: spec.relay_root.clone(),
            harness_home: spec.harness_home.clone(),
            workspace_root: spec.workspace_root.clone(),
            repositories: spec.repositories.clone(),
            report_directories: None,
            allow_empty_native: false,
            stage_path: stage_path.clone(),
            refresh_existing: false,
        },
        &SystemGit,
    )
    .unwrap();
    pack_checkpoint(&CheckpointPackSpec {
        protocol_version: CHECKPOINT_STAGING_PROTOCOL_VERSION,
        relay_root: spec.relay_root.clone(),
        stage_path,
        canonical_session: spec.canonical_session.clone(),
        output_path: spec.output_path.clone(),
    })
    .unwrap();
    let repository_archive = crate::archive::read_archive_repositories(&spec.output_path).unwrap();
    for payload in &repository_archive.manifest.payloads {
        if matches!(payload.role, PayloadRole::NativeArtifact { .. }) {
            assert!(!repository_archive.payloads.contains_key(&payload.path));
        }
    }
    let home = temp.path().join("restored-home");
    restore_checkpoint(
        &CheckpointRestoreSpec {
            report_root: None,
            archive_path: spec.output_path.clone(),
            workspace_root: spec.workspace_root.clone(),
            relay_root: temp.path().join("restored-relay"),
            harness_home: home.clone(),
            restore_repositories: false,
            restore_native: true,
            queue_policy: QueueRestorePolicy::Discard,
            primary_repository_root: None,
        },
        &SystemGit,
    )
    .unwrap();
    let restored_relative = restored_native_relative_path(
        HarnessKind::Claude,
        &relative,
        Some(&spec.workspace_root.join("app")),
    )
    .unwrap();
    let digest = |path: &Path| {
        let mut source = File::open(path).unwrap();
        let mut hash = Sha256::new();
        let mut buffer = [0u8; 65536];
        loop {
            let count = source.read(&mut buffer).unwrap();
            if count == 0 {
                break;
            }
            hash.update(&buffer[..count]);
        }
        hash.finalize()
    };
    let restored = home.join(restored_relative);
    assert_eq!(
        fs::metadata(&source).unwrap().len(),
        fs::metadata(&restored).unwrap().len()
    );
    assert_eq!(digest(&source), digest(&restored));
    eprintln!(
        "large native checkpoint round trip: {:?}",
        started.elapsed()
    );
}

fn artifact_bytes(artifact: &NativeArtifact) -> Vec<u8> {
    let mut bytes = Vec::new();
    artifact.reader().unwrap().read_to_end(&mut bytes).unwrap();
    bytes
}

// Hard-won: 055d8a772 review: parent runtime loss must not rewind a retained checkout or child state.
#[cfg(unix)]
#[test]
fn missing_parent_restore_preserves_current_components_and_retries_partial_failure() {
    let temp = tempfile::tempdir().unwrap();
    let (spec, _) = fixture(temp.path());
    let native_relative = PathBuf::from(format!("sessions/2026/08/09/rollout-{NATIVE}.jsonl"));
    let archived_native = vec![b'n'; 128 * 1024];
    fs::write(spec.harness_home.join(&native_relative), &archived_native).unwrap();
    export_checkpoint(&spec).unwrap();
    let checkout = spec.workspace_root.join("app");
    let current = checkout.join("README.md");
    fs::write(&current, b"current work after checkpoint").unwrap();
    let index = git(&checkout, &["ls-files", "--stage"]);
    let child_report = spec.workspace_root.join(".mj/agents/child/report.txt");
    fs::create_dir_all(child_report.parent().unwrap()).unwrap();
    fs::write(&child_report, b"current child report").unwrap();
    let restore = CheckpointRestoreSpec {
        archive_path: spec.output_path.clone(),
        workspace_root: spec.workspace_root.clone(),
        report_root: Some(spec.workspace_root.join(".mj/agents")),
        relay_root: temp.path().join("recovered-parent"),
        harness_home: temp.path().join("recovered-native"),
        restore_repositories: false,
        restore_native: true,
        queue_policy: QueueRestorePolicy::Restore,
        primary_repository_root: Some(checkout.clone()),
    };
    fs::create_dir_all(&restore.relay_root).unwrap();
    let seed = restore
        .relay_root
        .join(mj_core::relay::RESTORED_RELAY_SEED_FILE);
    let mut current_projection = spec.canonical_session.clone();
    current_projection.event_frontier = 27;
    current_projection.event_frontier_digest = "b".repeat(64);
    current_projection.queued_prompts.clear();
    let current_seed =
        relay_seed_for_restore(&current_projection, true, QueueRestorePolicy::Restore).unwrap();
    std::os::unix::fs::symlink(&current, &seed).unwrap();
    assert!(
        restore_missing_parent_checkpoint(&restore, &NoNativeCheckpointState, Some(&current_seed))
            .is_err()
    );
    assert_eq!(
        fs::read(&current).unwrap(),
        b"current work after checkpoint"
    );
    assert_eq!(
        fs::read(restore.harness_home.join(&native_relative)).unwrap(),
        archived_native
    );
    fs::remove_file(&seed).unwrap();
    // Hard-won: 98a60381e: a leftover seed must not replay completed work after journal loss.
    fs::write(
        &seed,
        serde_json::to_vec(
            &relay_seed_for_restore(&spec.canonical_session, true, QueueRestorePolicy::Restore)
                .unwrap(),
        )
        .unwrap(),
    )
    .unwrap();
    let retry =
        restore_missing_parent_checkpoint(&restore, &NoNativeCheckpointState, Some(&current_seed))
            .unwrap();
    assert!(!retry.native_restored);
    assert!(retry.relay_restored);
    let recovered_seed: mj_core::relay::RestoredRelaySeed =
        serde_json::from_slice(&fs::read(&seed).unwrap()).unwrap();
    assert_eq!(recovered_seed.event_frontier, 27);
    assert!(
        recovered_seed.queued_prompts.is_empty(),
        "the archive must not replay already completed queued work"
    );
    fs::write(
        restore.harness_home.join(&native_relative),
        b"newer native history",
    )
    .unwrap();
    let relay = restore.relay_root.join(mj_core::relay::RELAY_STATE_FILE);
    fs::write(&relay, b"current relay state").unwrap();
    let repeated =
        restore_missing_parent_checkpoint(&restore, &NoNativeCheckpointState, Some(&current_seed))
            .unwrap();
    assert!(!repeated.native_restored && !repeated.relay_restored);
    assert_eq!(fs::read(&relay).unwrap(), b"current relay state");
    assert_eq!(
        fs::read(restore.harness_home.join(&native_relative)).unwrap(),
        b"newer native history"
    );
    assert_eq!(
        fs::read(&current).unwrap(),
        b"current work after checkpoint"
    );
    assert_eq!(fs::read(&child_report).unwrap(), b"current child report");
    assert_eq!(git(&checkout, &["ls-files", "--stage"]), index);
    let mut from_store = restore.clone();
    from_store.archive_path = temp.path().join("no-recovery-archive");
    from_store.relay_root = temp.path().join("runtime-from-store");
    from_store.restore_native = false;
    let result = restore_missing_parent_checkpoint(
        &from_store,
        &NoNativeCheckpointState,
        Some(&current_seed),
    )
    .unwrap();
    assert!(result.relay_restored && !result.native_restored);
    assert_eq!(
        fs::read(from_store.harness_home.join(&native_relative)).unwrap(),
        b"newer native history"
    );
}

#[test]
fn full_restore_relocates_legacy_opencode_wal_archive() {
    let temp = tempfile::tempdir().unwrap();
    let (spec, _) = fixture(temp.path());
    export_checkpoint(&spec).unwrap();
    let original = read_archive_verified(&spec.output_path).unwrap();
    let mut session = original.manifest.session.clone();
    session.harness_kind = HarnessKind::OpenCode;
    let id = session.native_session_id.clone();
    let source = temp.path().join("legacy.db");
    let live = rusqlite::Connection::open(&source).unwrap();
    live.execute_batch(
        "PRAGMA journal_mode=WAL;
         PRAGMA wal_autocheckpoint=0;
         CREATE TABLE session_v2 (id TEXT PRIMARY KEY, directory TEXT);
         PRAGMA wal_checkpoint(TRUNCATE);",
    )
    .unwrap();
    let main = fs::read(&source).unwrap();
    live.execute("INSERT INTO session_v2 VALUES (?1, '/old/app')", [&id])
        .unwrap();
    assert_eq!(fs::read(&source).unwrap(), main);
    let wal = fs::read(temp.path().join("legacy.db-wal")).unwrap();
    drop(live);

    let relative = PathBuf::from(".data/opencode/opencode.db");
    let legacy = temp.path().join("legacy.hel.zip");
    write_archive_hashed(
        &legacy,
        &ArchiveInput {
            session,
            target: original.manifest.target.clone(),
            bundle: original.manifest.bundle.clone(),
            canonical_session: original.canonical_session().unwrap(),
            repositories: original
                .manifest
                .repositories
                .iter()
                .map(|repository| archived_repository_snapshot(&original, repository).unwrap())
                .collect(),
            native_artifacts: vec![
                NativeArtifact {
                    relative_path: relative.clone(),
                    data: main.into(),
                    mode: 0o600,
                },
                NativeArtifact {
                    relative_path: PathBuf::from(".data/opencode/opencode.db-wal"),
                    data: wal.into(),
                    mode: 0o600,
                },
            ],
        },
    )
    .unwrap();

    let target_cwd = temp.path().join("relocated/app");
    let home = temp.path().join("restored-home");
    restore_checkpoint(
        &CheckpointRestoreSpec {
            archive_path: legacy,
            workspace_root: spec.workspace_root,
            report_root: None,
            relay_root: temp.path().join("restored-relay"),
            harness_home: home.clone(),
            restore_repositories: false,
            restore_native: true,
            queue_policy: QueueRestorePolicy::Discard,
            primary_repository_root: Some(target_cwd.clone()),
        },
        &SystemGit,
    )
    .unwrap();
    assert!(!home.join(".data/opencode/opencode.db-wal").exists());
    assert!(!home.join(".data/opencode/opencode.db-shm").exists());
    let database = rusqlite::Connection::open(home.join(relative)).unwrap();
    let directory: String = database
        .query_row(
            "SELECT directory FROM session_v2 WHERE id = ?1",
            [&id],
            |row| row.get(0),
        )
        .unwrap();
    assert_eq!(Path::new(&directory), target_cwd);
}

// Hard-won: bd6363001 review: publishing a SQLite database before its WAL made retry silently lose conversation rows.
#[cfg(unix)]
#[test]
fn missing_sqlite_recovery_publishes_a_complete_wal_snapshot_before_other_artifact_failures() {
    let temp = tempfile::tempdir().unwrap();
    let (spec, _) = fixture(temp.path());
    export_checkpoint(&spec).unwrap();
    let original = read_archive_verified(&spec.output_path).unwrap();
    let source = temp.path().join("legacy.db");
    let live = rusqlite::Connection::open(&source).unwrap();
    live.execute_batch("PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; CREATE TABLE conversation(id TEXT PRIMARY KEY, body TEXT); PRAGMA wal_checkpoint(TRUNCATE);").unwrap();
    let body = "conversation only in WAL ".repeat(8192);
    live.execute("INSERT INTO conversation VALUES ('wal-only', ?1)", [&body])
        .unwrap();
    let wal = fs::read(temp.path().join("legacy.db-wal")).unwrap();
    assert!(wal.len() > 64 * 1024);
    let mut session = original.manifest.session.clone();
    session.harness_kind = HarnessKind::OpenCode;
    let relative = PathBuf::from(".data/opencode/opencode.db");
    let legacy = temp.path().join("legacy.hel.zip");
    write_archive_hashed(
        &legacy,
        &ArchiveInput {
            session,
            target: original.manifest.target.clone(),
            bundle: original.manifest.bundle.clone(),
            canonical_session: original.canonical_session().unwrap(),
            repositories: original
                .manifest
                .repositories
                .iter()
                .map(|repository| archived_repository_snapshot(&original, repository).unwrap())
                .collect(),
            native_artifacts: vec![
                NativeArtifact {
                    relative_path: relative.clone(),
                    data: fs::read(&source).unwrap().into(),
                    mode: 0o600,
                },
                NativeArtifact {
                    relative_path: PathBuf::from(".data/opencode/opencode.db-wal"),
                    data: wal.into(),
                    mode: 0o600,
                },
                NativeArtifact {
                    relative_path: PathBuf::from("blocked/late-artifact"),
                    data: b"last artifact".to_vec().into(),
                    mode: 0o600,
                },
            ],
        },
    )
    .unwrap();
    drop(live);
    let home = temp.path().join("recovered-home");
    fs::create_dir_all(&home).unwrap();
    let current = temp.path().join("current-files");
    fs::create_dir(&current).unwrap();
    std::os::unix::fs::symlink(&current, home.join("blocked")).unwrap();
    let restore = CheckpointRestoreSpec {
        archive_path: legacy,
        workspace_root: spec.workspace_root.clone(),
        report_root: None,
        relay_root: temp.path().join("recovered-relay"),
        harness_home: home.clone(),
        restore_repositories: false,
        restore_native: true,
        queue_policy: QueueRestorePolicy::Discard,
        primary_repository_root: Some(spec.workspace_root.join("app")),
    };
    assert!(restore_missing_parent_checkpoint(&restore, &NoNativeCheckpointState, None).is_err());
    assert!(home.join(&relative).is_file());
    assert!(!home.join(".data/opencode/opencode.db-wal").exists());
    assert!(!home.join(".data/opencode/opencode.db-shm").exists());
    let database = rusqlite::Connection::open(home.join(&relative)).unwrap();
    assert_eq!(
        database
            .query_row(
                "SELECT body FROM conversation WHERE id='wal-only'",
                [],
                |row| row.get::<_, String>(0)
            )
            .unwrap(),
        body
    );
    drop(database);
    fs::remove_file(home.join("blocked")).unwrap();
    restore_missing_parent_checkpoint(&restore, &NoNativeCheckpointState, None).unwrap();
    let database = rusqlite::Connection::open(home.join(&relative)).unwrap();
    database
        .execute("UPDATE conversation SET body='newer conversation'", [])
        .unwrap();
    drop(database);
    restore_missing_parent_checkpoint(&restore, &NoNativeCheckpointState, None).unwrap();
    let database = rusqlite::Connection::open(home.join(&relative)).unwrap();
    assert_eq!(
        database
            .query_row("SELECT body FROM conversation", [], |row| row
                .get::<_, String>(0))
            .unwrap(),
        "newer conversation"
    );
}

#[test]
fn origin_delta_export_accepts_a_preserved_legacy_capture_launch() {
    use mj_core::worker_suspend as wire;

    let temp = tempfile::tempdir().unwrap();
    let (mut spec, _) = fixture(temp.path());
    let checkout = spec.workspace_root.join("app");
    let origin = temp.path().join("origin.git");
    let origin = origin.to_str().unwrap();
    git(&checkout, &["clone", "--bare", ".", origin]);
    git(&checkout, &["remote", "set-url", "origin", origin]);
    spec.repositories[0].capture = CheckpointRepositoryCapture::OriginDelta;
    spec.protocol_version =
        CheckpointRepositoryCapture::export_protocol_version(&spec.repositories);
    let legacy_launch = json!({
        "run_mode": "checkpoint_only",
        "session_id": spec.session.id,
        "harness": "codex",
        "bridge_command": "codex-acp",
        "bridge_args": [],
        "environment": {},
        "cwd": checkout,
        "force_unrestricted_mode": true
    });
    wire::write(&spec.relay_root, "launch.json", &legacy_launch).unwrap();
    wire::write(
        &spec.relay_root,
        wire::REQUEST,
        &json!({
            "operation": "origin-delta-suspend-legacy",
            "worker": {"pid": 42, "start": 0},
            "checkout": checkout
        }),
    )
    .unwrap();
    wire::write(
        &spec.relay_root,
        wire::RECEIPT,
        &json!({"operation": "other-suspend", "error": null}),
    )
    .unwrap();
    let error = export_checkpoint(&spec).unwrap_err();
    assert!(
        error.to_string().contains("successful quiescence receipt"),
        "{error:#}"
    );

    wire::write(
        &spec.relay_root,
        wire::RECEIPT,
        &json!({"operation": "origin-delta-suspend-legacy", "error": null}),
    )
    .unwrap();
    export_checkpoint(&spec).unwrap();
    let archive = read_archive_verified(&spec.output_path).unwrap();
    assert!(
        archive.manifest.repositories[0]
            .metadata
            .origin_delta
            .is_some()
    );
}

#[test]
fn origin_delta_raw_export_captures_post_launch_work_without_quiescence_receipt() {
    let temp = tempfile::tempdir().unwrap();
    let (mut spec, _) = fixture(temp.path());
    let checkout = spec
        .workspace_root
        .join(&spec.repositories[0].relative_destination);
    git(&checkout, &["branch", "pre-launch-branch"]);
    fs::write(checkout.join("README.md"), "pre-launch stash\n").unwrap();
    git(&checkout, &["stash", "push", "-m", "pre-launch stash"]);

    crate::snapshot::record_launch_if_absent(&SystemGit, &checkout, &spec.session.id).unwrap();

    git(&checkout, &["checkout", "-b", "post-launch-branch"]);
    fs::write(checkout.join("post.txt"), "post-launch commit\n").unwrap();
    git(&checkout, &["add", "post.txt"]);
    git(&checkout, &["commit", "-m", "post-launch commit"]);
    fs::write(checkout.join("post.txt"), "post-launch stash\n").unwrap();
    git(&checkout, &["stash", "push", "-m", "post-launch stash"]);
    fs::write(checkout.join("post.txt"), "unstaged edit\n").unwrap();
    fs::write(checkout.join("untracked.txt"), "untracked file\n").unwrap();

    spec.repositories[0].capture = CheckpointRepositoryCapture::OriginDeltaRaw;
    spec.protocol_version =
        CheckpointRepositoryCapture::export_protocol_version(&spec.repositories);
    assert_eq!(
        spec.protocol_version,
        CHECKPOINT_ORIGIN_DELTA_EXPORT_PROTOCOL_VERSION
    );

    export_checkpoint(&spec).unwrap();
    let archive = read_archive_verified(&spec.output_path).unwrap();
    let repository = &archive.manifest.repositories[0];
    assert!(repository.origin_delta_pack_path.is_some());
    let delta = repository
        .metadata
        .origin_delta
        .as_ref()
        .expect("origin_delta metadata");
    assert!(delta.origin_url.is_some());
    assert!(delta.refs.contains_key("refs/heads/post-launch-branch"));
    assert!(!delta.refs.contains_key("refs/heads/pre-launch-branch"));
    assert_eq!(delta.stash.len(), 1);
    assert_eq!(
        fs::read_to_string(checkout.join("untracked.txt")).unwrap(),
        "untracked file\n"
    );
}

#[test]
fn origin_delta_raw_export_handles_originless_repository() {
    let temp = tempfile::tempdir().unwrap();
    let (mut spec, _) = fixture(temp.path());
    let checkout = spec
        .workspace_root
        .join(&spec.repositories[0].relative_destination);
    git(&checkout, &["remote", "remove", "origin"]);

    spec.repositories[0].capture = CheckpointRepositoryCapture::OriginDeltaRaw;
    spec.protocol_version =
        CheckpointRepositoryCapture::export_protocol_version(&spec.repositories);

    export_checkpoint(&spec).unwrap();
    let archive = read_archive_verified(&spec.output_path).unwrap();
    let repository = &archive.manifest.repositories[0];
    assert!(repository.origin_delta_pack_path.is_none());
    assert!(repository.metadata.origin.is_empty());
    let delta = repository
        .metadata
        .origin_delta
        .as_ref()
        .expect("origin_delta metadata");
    assert!(delta.origin_url.is_none());
}

#[test]
fn origin_delta_cutoff_export_and_restore_round_trips_without_origin() {
    let temp = tempfile::tempdir().unwrap();
    let (mut spec, _) = fixture(temp.path());
    let checkout = spec
        .workspace_root
        .join(&spec.repositories[0].relative_destination);
    let cutoff = git(&checkout, &["rev-parse", "HEAD"]);
    git(&checkout, &["remote", "remove", "origin"]);

    // Prepare a fresh cutoff destination clone before making post-cutoff edits.
    let restore_root = temp.path().join("restore-workspace");
    let restore_checkout = restore_root.join(&spec.repositories[0].relative_destination);
    fs::create_dir_all(&restore_checkout).unwrap();
    git(&restore_checkout, &["init", "-b", "main"]);
    git(&restore_checkout, &["config", "user.name", "Test"]);
    git(
        &restore_checkout,
        &["config", "user.email", "test@example.com"],
    );
    git(
        &restore_checkout,
        &["fetch", checkout.to_str().unwrap(), &cutoff],
    );
    git(&restore_checkout, &["checkout", "-B", "main", "FETCH_HEAD"]);

    // Make commits, branch, stash, and staged/unstaged edits past cutoff.
    git(&checkout, &["checkout", "-b", "cutoff-branch"]);
    fs::write(checkout.join("README.md"), "cutoff commit\n").unwrap();
    git(&checkout, &["add", "README.md"]);
    git(&checkout, &["commit", "-m", "cutoff commit"]);
    let expected_head = git(&checkout, &["rev-parse", "HEAD"]);
    fs::write(checkout.join("README.md"), "stashed cutoff edit\n").unwrap();
    git(&checkout, &["stash", "push", "-m", "cutoff stash"]);
    fs::write(checkout.join("README.md"), "staged cutoff edit\n").unwrap();
    git(&checkout, &["add", "README.md"]);
    fs::write(checkout.join("README.md"), "unstaged cutoff edit\n").unwrap();

    spec.repositories[0].capture = CheckpointRepositoryCapture::OriginDeltaCutoff {
        exclude_commits: vec![cutoff.clone()],
    };
    spec.repositories[0].origin_override = None;
    spec.protocol_version =
        CheckpointRepositoryCapture::export_protocol_version(&spec.repositories);
    assert_eq!(
        spec.protocol_version,
        CHECKPOINT_ORIGIN_DELTA_EXPORT_PROTOCOL_VERSION
    );

    export_checkpoint(&spec).unwrap();
    let archive = read_archive_verified(&spec.output_path).unwrap();
    let repository = &archive.manifest.repositories[0];
    assert!(repository.origin_delta_pack_path.is_some());
    assert!(repository.metadata.origin.is_empty());
    let delta = repository
        .metadata
        .origin_delta
        .as_ref()
        .expect("origin_delta metadata");
    assert!(delta.history_cutoff);
    assert!(delta.origin_url.is_none());

    restore_repositories(&spec.output_path, &restore_root, &SystemGit).unwrap();
    assert_eq!(
        git(&restore_checkout, &["rev-parse", "HEAD"]),
        expected_head
    );
    assert_eq!(
        git(&restore_checkout, &["branch", "--show-current"]),
        "cutoff-branch"
    );
    assert_eq!(
        fs::read_to_string(restore_checkout.join("README.md")).unwrap(),
        "unstaged cutoff edit\n"
    );
    assert_eq!(
        git(&restore_checkout, &["show", ":README.md"]),
        "staged cutoff edit"
    );
    assert_eq!(
        git(&restore_checkout, &["stash", "list"]).lines().count(),
        1
    );
    let origin = SystemGit
        .run(
            &restore_checkout,
            &crate::archive::GitCommand {
                arguments: vec!["remote".into(), "get-url".into(), "origin".into()],
                ..Default::default()
            },
        )
        .unwrap();
    assert_ne!(origin.status, 0);
}

#[test]
fn origin_delta_capture_records_the_managed_launch_base_and_restore_puts_it_back() {
    let temp = tempfile::tempdir().unwrap();
    let (mut spec, _) = fixture(temp.path());
    let checkout = spec
        .workspace_root
        .join(&spec.repositories[0].relative_destination);
    let cutoff = git(&checkout, &["rev-parse", "HEAD"]);
    git(&checkout, &["remote", "remove", "origin"]);
    git(&checkout, &["config", "mj.remoteWorkspace", "true"]);
    git(&checkout, &["config", "mj.baseCommit", &cutoff]);

    // Provisioning marks the fresh workspace with its own HEAD as the base,
    // which after a restore is not the base the session started from.
    let restore_root = temp.path().join("restore-workspace");
    let restore_checkout = restore_root.join(&spec.repositories[0].relative_destination);
    fs::create_dir_all(&restore_checkout).unwrap();
    git(&restore_checkout, &["init", "-b", "main"]);
    git(
        &restore_checkout,
        &["fetch", checkout.to_str().unwrap(), &cutoff],
    );
    git(&restore_checkout, &["checkout", "-B", "main", "FETCH_HEAD"]);
    git(&checkout, &["checkout", "-b", "later"]);
    fs::write(checkout.join("later.txt"), "later\n").unwrap();
    git(&checkout, &["add", "later.txt"]);
    git(&checkout, &["commit", "-m", "later"]);
    git(&restore_checkout, &["config", "mj.remoteWorkspace", "true"]);
    git(
        &restore_checkout,
        &["config", "mj.baseCommit", &"1".repeat(40)],
    );

    spec.repositories[0].capture = CheckpointRepositoryCapture::OriginDeltaCutoff {
        exclude_commits: vec![cutoff.clone()],
    };
    spec.repositories[0].origin_override = None;
    spec.protocol_version =
        CheckpointRepositoryCapture::export_protocol_version(&spec.repositories);
    export_checkpoint(&spec).unwrap();
    let archive = read_archive_verified(&spec.output_path).unwrap();
    let metadata = &archive.manifest.repositories[0].metadata;
    assert_eq!(metadata.base_commit, cutoff);
    assert!(!metadata.remote_workspace);

    restore_repositories(&spec.output_path, &restore_root, &SystemGit).unwrap();
    assert_eq!(git(&restore_checkout, &["config", "mj.baseCommit"]), cutoff);
    assert_eq!(
        git(&restore_checkout, &["rev-parse", "refs/mj/base"]),
        cutoff
    );
    assert_eq!(
        git(&restore_checkout, &["config", "mj.remoteWorkspace"]),
        "true"
    );
}

#[test]
fn origin_delta_cutoff_export_allows_empty_pack_at_cutoff() {
    let temp = tempfile::tempdir().unwrap();
    let (mut spec, _) = fixture(temp.path());
    let checkout = spec
        .workspace_root
        .join(&spec.repositories[0].relative_destination);
    let cutoff = git(&checkout, &["rev-parse", "HEAD"]);
    git(&checkout, &["remote", "remove", "origin"]);

    spec.repositories[0].capture = CheckpointRepositoryCapture::OriginDeltaCutoff {
        exclude_commits: vec![cutoff],
    };
    spec.repositories[0].origin_override = None;
    spec.protocol_version =
        CheckpointRepositoryCapture::export_protocol_version(&spec.repositories);

    export_checkpoint(&spec).unwrap();
    let archive = read_archive_verified(&spec.output_path).unwrap();
    let repository = &archive.manifest.repositories[0];
    assert!(repository.origin_delta_pack_path.is_none());
    assert!(repository.metadata.origin.is_empty());
    // A checkout that is not a managed workspace records no base, as every
    // archive written before the base was recorded does.
    assert!(repository.metadata.base_commit.is_empty());
    let delta = repository
        .metadata
        .origin_delta
        .as_ref()
        .expect("origin_delta metadata");
    assert!(delta.history_cutoff);
    assert!(delta.origin_url.is_none());
}

#[test]
fn restore_checkpoint_with_notices_uses_primary_repository_root_for_origin_delta() {
    let temp = tempfile::tempdir().unwrap();
    let (mut spec, _) = fixture(temp.path());
    let checkout = spec
        .workspace_root
        .join(&spec.repositories[0].relative_destination);
    let origin = temp.path().join("origin.git");
    fs::create_dir_all(&origin).unwrap();
    git(&origin, &["init", "--bare", "--initial-branch=main"]);
    let origin_url = origin.to_string_lossy().into_owned();
    git(&checkout, &["remote", "set-url", "origin", &origin_url]);
    git(&checkout, &["push", "-u", "origin", "HEAD:main"]);

    crate::snapshot::record_launch_if_absent(&SystemGit, &checkout, &spec.session.id).unwrap();

    // Make an unpushed commit and a working-tree edit in the source checkout.
    git(&checkout, &["checkout", "-b", "feature/cross-target"]);
    fs::write(checkout.join("cross.txt"), "from raw checkout\n").unwrap();
    git(&checkout, &["add", "cross.txt"]);
    git(&checkout, &["commit", "-m", "cross-target commit"]);
    fs::write(checkout.join("cross.txt"), "dirty edit\n").unwrap();

    // Capture under HOST_CHECKOUT_REPOSITORY ("project") with a different
    // relative_destination than the container's primary_repository_root.
    spec.bundle.primary_repository = "project".into();
    spec.repositories[0].id = "project".into();
    spec.repositories[0].capture = CheckpointRepositoryCapture::OriginDeltaRaw;
    spec.protocol_version =
        CheckpointRepositoryCapture::export_protocol_version(&spec.repositories);
    export_checkpoint(&spec).unwrap();

    // Provision a fresh container-style workspace where the primary repo sits at
    // `<workspace_root>/container-repo` (not `<workspace_root>/<relative_destination>`).
    let restore_ws = temp.path().join("container-ws");
    let primary_root = restore_ws.join("container-repo");
    fs::create_dir_all(&restore_ws).unwrap();
    let clone = std::process::Command::new("git")
        .args(["clone", "--no-checkout", &origin_url])
        .arg(&primary_root)
        .output()
        .unwrap();
    assert!(
        clone.status.success(),
        "git clone failed: {}",
        String::from_utf8_lossy(&clone.stderr)
    );

    let restore_spec = CheckpointRestoreSpec {
        archive_path: spec.output_path.clone(),
        workspace_root: restore_ws.clone(),
        report_root: None,
        relay_root: temp.path().join("relay"),
        harness_home: temp.path().join("home"),
        restore_repositories: true,
        restore_native: false,
        queue_policy: QueueRestorePolicy::Restore,
        primary_repository_root: Some(primary_root.clone()),
    };
    let notices =
        restore_checkpoint_with_notices(&restore_spec, &SystemGit, &NoNativeCheckpointState)
            .unwrap();
    assert!(
        notices.is_empty(),
        "clean restore should emit no unexpected notices: {notices:?}"
    );
    assert_eq!(
        git(&primary_root, &["symbolic-ref", "--short", "HEAD"]),
        "feature/cross-target"
    );
    assert_eq!(
        fs::read_to_string(primary_root.join("cross.txt")).unwrap(),
        "dirty edit\n"
    );
}

#[test]
fn native_use_evidence_overrides_empty_transcript_and_content_matches_detects_change() {
    let base_empty = CanonicalSessionSnapshot {
        uncertain_steering: None,
        command_ledger: None,
        assessment_state: None,
        notification_stack: None,
        event_frontier: 2,
        event_frontier_digest: "a".repeat(64),
        session: CanonicalSessionState {
            execution: CanonicalExecutionState::Idle,
            last_activity_at_ms: Some(10),
            session_title: None,
            configuration: Default::default(),
        },
        transcript: Vec::new(),
        queued_prompts: Vec::new(),
        mailbox: None,
        native_use_evidence: None,
        pending_prompt_context: None,
    };

    // Legacy archive (no evidence): empty transcript falls back to current_native_session_received_prompt == false.
    let legacy_seed =
        relay_seed_for_restore(&base_empty, true, QueueRestorePolicy::Restore).unwrap();
    assert!(legacy_seed.native_session_unused);
    assert!(legacy_seed.native_use_evidence.is_none());

    // Worker-owned Used or Unknown evidence overrides empty transcript: native_session_unused must be false.
    for usage in [
        mj_core::relay::NativeSessionUse::Used,
        mj_core::relay::NativeSessionUse::Unknown,
    ] {
        let mut with_evidence = base_empty.clone();
        with_evidence.native_use_evidence = Some(mj_core::relay::NativeSessionUseEvidence {
            version: 1,
            native_session_id: "native-1".into(),
            opened_ordinal: Some(1),
            usage,
        });
        let seed =
            relay_seed_for_restore(&with_evidence, true, QueueRestorePolicy::Restore).unwrap();
        assert!(
            !seed.native_session_unused,
            "evidence {usage:?} must refuse unexplained replacement even with empty transcript"
        );
        assert_eq!(seed.native_use_evidence, with_evidence.native_use_evidence);
    }

    // Worker-owned Unused evidence authorizes replacement when native_continuity is kept.
    let mut unused_snap = base_empty.clone();
    unused_snap.native_use_evidence = Some(mj_core::relay::NativeSessionUseEvidence {
        version: 1,
        native_session_id: "native-1".into(),
        opened_ordinal: Some(1),
        usage: mj_core::relay::NativeSessionUse::Unused,
    });
    let unused_seed =
        relay_seed_for_restore(&unused_snap, true, QueueRestorePolicy::Restore).unwrap();
    assert!(unused_seed.native_session_unused);

    // content_matches must detect Unused -> Unknown even with identical transcript.
    let mut unknown_snap = unused_snap.clone();
    unknown_snap.native_use_evidence.as_mut().unwrap().usage =
        mj_core::relay::NativeSessionUse::Unknown;
    assert!(
        !unused_snap.content_matches(&unknown_snap),
        "content_matches must not mask Unused -> Unknown evidence flip"
    );
}

#[test]
fn live_sync_sqlite_staging_keeps_wal_and_removes_credentials() {
    let temp = tempfile::tempdir().unwrap();
    let home = temp.path().join("home");
    let data = home.join(".data/opencode");
    let staging = temp.path().join("staging");
    fs::create_dir_all(&data).unwrap();
    fs::create_dir_all(&staging).unwrap();
    let live = rusqlite::Connection::open(data.join("opencode.db")).unwrap();
    live.execute_batch("PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; CREATE TABLE credential (secret TEXT); INSERT INTO credential VALUES ('secret'); CREATE TABLE session (value TEXT); INSERT INTO session VALUES ('live');").unwrap();
    let selected =
        collect_native_sync_artifacts(HarnessKind::OpenCode, &home, "session", false, &staging)
            .unwrap();
    assert_eq!(selected.len(), 1);
    let item = &selected[0];
    assert!(item.derived);
    assert_eq!(item.sync_type, mj_core::relay::SyncType::SqlitePages);
    let mj_core::archive::NativeArtifactData::File(path) = &item.artifact.data else {
        panic!("database must be staged to disk")
    };
    assert!(path.starts_with(&staging));
    let copy = rusqlite::Connection::open(path).unwrap();
    let session: String = copy
        .query_row("SELECT value FROM session", [], |row| row.get(0))
        .unwrap();
    let credentials: i64 = copy
        .query_row("SELECT count(*) FROM credential", [], |row| row.get(0))
        .unwrap();
    assert_eq!(session, "live");
    assert_eq!(credentials, 0);
}

#[test]
fn mirror_archive_restores_git_and_native_to_fresh_workspace() {
    use crate::mirror::{Manifest, ManifestFile, synthesize_mirror_archive};
    use mj_core::relay::{GitCapture, SyncType};
    use sha2::{Digest, Sha256};
    let temp = tempfile::tempdir().unwrap();
    let (spec, _) = fixture(temp.path());
    let checkout = spec.workspace_root.join("app");
    let origin = temp.path().join("origin.git");
    fs::create_dir_all(&origin).unwrap();
    git(&origin, &["init", "--bare"]);
    git(
        &checkout,
        &["remote", "set-url", "origin", origin.to_str().unwrap()],
    );
    git(&checkout, &["push", "origin", "HEAD:master"]);
    fs::write(checkout.join("new"), b"committed").unwrap();
    git(&checkout, &["add", "new"]);
    git(&checkout, &["commit", "-m", "new"]);
    let expected = git(&checkout, &["rev-parse", "HEAD"]);
    fs::write(checkout.join("new"), b"tracked edit").unwrap();
    export_checkpoint(&spec).unwrap();
    let mut repository = crate::archive::read_checkpoint_manifest(&spec.output_path)
        .unwrap()
        .repositories
        .remove(0)
        .metadata;
    let destination_id = repository.id.clone();
    repository.id = "host-checkout".into();
    let mirror_dir = temp.path().join("mirror");
    fs::create_dir_all(&mirror_dir).unwrap();
    let snapshot = crate::snapshot::capture_live_workspace_snapshot(
        &SystemGit,
        &checkout,
        &mirror_dir.join("pack"),
        None,
        None,
    )
    .unwrap();
    if let Some(pack) = &snapshot.pack {
        fs::copy(pack, mirror_dir.join("pack")).unwrap();
    }
    fs::write(
        mirror_dir.join("metadata"),
        serde_json::to_vec(&snapshot.metadata).unwrap(),
    )
    .unwrap();
    fs::write(
        mirror_dir.join("checkout"),
        br#"{"checkout_subdirectory":null}"#,
    )
    .unwrap();
    fs::write(mirror_dir.join("native"), b"native\npartial").unwrap();
    let mut files = Vec::new();
    let mut add = |name: &str, storage: &str, kind| {
        let bytes = fs::read(mirror_dir.join(storage)).unwrap();
        let hash = lower_hex(Sha256::digest(&bytes));
        files.push(ManifestFile {
            path: name.into(),
            sync_type: kind,
            inode: None,
            storage: storage.into(),
            len: bytes.len() as u64,
            sha256: (kind == SyncType::WholeFile).then(|| hash.clone()),
            chunk_hashes: if kind == SyncType::AppendLog {
                vec![hash]
            } else {
                vec![]
            },
            tail_sha256: None,
            page_size: None,
            page_hashes: vec![],
            patches: vec![],
        });
    };
    add("git/metadata.json", "metadata", SyncType::WholeFile);
    add("git/checkout.json", "checkout", SyncType::WholeFile);
    if snapshot.pack.is_some() {
        add("git/pack", "pack", SyncType::WholeFile);
    }
    add(
        &format!("native/sessions/2026/08/09/rollout-{NATIVE}.jsonl"),
        "native",
        SyncType::AppendLog,
    );
    let manifest = Manifest {
        repositories_covered: Vec::new(),
        primary_repository: Some("host-checkout".into()),
        files,
        worker_fields_ordinal: 0,
        trigger: "test".into(),
        git: GitCapture::Captured,
        git_ordinal: None,
        git_ordinals: Default::default(),
        retained_checkouts: Default::default(),
        git_capture_times: None,
        history_only: false,
        git_notices: vec![],
    };
    let archive = synthesize_mirror_archive(
        &mirror_dir,
        &manifest,
        spec.canonical_session,
        spec.session,
        spec.target,
        spec.bundle,
        vec![repository],
        Some(("host-checkout", &destination_id)),
        temp.path(),
    )
    .unwrap();
    assert_eq!(archive.manifest.repositories[0].metadata.id, destination_id);
    fs::remove_dir_all(&checkout).unwrap();
    let workspace = temp.path().join("restored");
    fs::create_dir_all(&workspace).unwrap();
    let primary = workspace.join("app");
    git(
        &workspace,
        &[
            "clone",
            "--no-checkout",
            origin.to_str().unwrap(),
            primary.to_str().unwrap(),
        ],
    );
    let home = temp.path().join("restored-home");
    restore_checkpoint(
        &CheckpointRestoreSpec {
            archive_path: archive.path.clone(),
            workspace_root: workspace,
            report_root: None,
            relay_root: temp.path().join("restored-relay"),
            harness_home: home.clone(),
            restore_repositories: true,
            restore_native: true,
            queue_policy: QueueRestorePolicy::Restore,
            primary_repository_root: Some(primary.clone()),
        },
        &SystemGit,
    )
    .unwrap();
    assert_eq!(git(&primary, &["rev-parse", "HEAD"]), expected);
    assert_eq!(fs::read(primary.join("new")).unwrap(), b"tracked edit");
    assert_eq!(
        fs::read(home.join(format!("sessions/2026/08/09/rollout-{NATIVE}.jsonl"))).unwrap(),
        b"native\n"
    );
}

#[test]
fn multi_repo_live_mirror_archive_restores_git_and_native_to_fresh_workspace() {
    use crate::mirror::{Manifest, ManifestFile, synthesize_mirror_archive};
    use mj_core::relay::{GitCapture, SyncType};
    use sha2::{Digest, Sha256};
    let temp = tempfile::tempdir().unwrap();
    let (spec, _) = fixture(temp.path());
    let checkout = spec.workspace_root.join("app");
    let origin = temp.path().join("origin.git");
    fs::create_dir_all(&origin).unwrap();
    git(&origin, &["init", "--bare"]);
    git(
        &checkout,
        &["remote", "set-url", "origin", origin.to_str().unwrap()],
    );
    git(&checkout, &["push", "origin", "HEAD:master"]);
    fs::write(checkout.join("new"), b"committed").unwrap();
    git(&checkout, &["add", "new"]);
    git(&checkout, &["commit", "-m", "new"]);
    let expected = git(&checkout, &["rev-parse", "HEAD"]);
    export_checkpoint(&spec).unwrap();
    let repository = crate::archive::read_checkpoint_manifest(&spec.output_path)
        .unwrap()
        .repositories
        .remove(0)
        .metadata;
    let secondary = temp.path().join("secondary");
    git(
        temp.path(),
        &[
            "clone",
            origin.to_str().unwrap(),
            secondary.to_str().unwrap(),
        ],
    );
    git(&secondary, &["config", "user.name", "Test"]);
    git(&secondary, &["config", "user.email", "test@example.com"]);
    fs::write(secondary.join("other"), b"second work").unwrap();
    git(&secondary, &["add", "other"]);
    git(&secondary, &["commit", "-m", "second"]);
    let secondary_head = git(&secondary, &["rev-parse", "HEAD"]);
    let mut second_repository = repository.clone();
    second_repository.id = "second".into();
    second_repository.relative_destination = "second".into();
    let mirror_dir = temp.path().join("mirror");
    fs::create_dir_all(&mirror_dir).unwrap();
    let snapshot = crate::snapshot::capture_live_workspace_snapshot(
        &SystemGit,
        &checkout,
        &mirror_dir.join("pack"),
        None,
        None,
    )
    .unwrap();
    if let Some(pack) = &snapshot.pack {
        fs::copy(pack, mirror_dir.join("pack")).unwrap();
    }
    fs::write(
        mirror_dir.join("metadata"),
        serde_json::to_vec(&snapshot.metadata).unwrap(),
    )
    .unwrap();
    fs::write(
        mirror_dir.join("checkout"),
        br#"{"checkout_subdirectory":null}"#,
    )
    .unwrap();
    let second_snapshot = crate::snapshot::capture_live_workspace_snapshot(
        &SystemGit,
        &secondary,
        &mirror_dir.join("second-pack"),
        None,
        None,
    )
    .unwrap();
    if let Some(pack) = &second_snapshot.pack {
        fs::copy(pack, mirror_dir.join("second-pack")).unwrap();
    }
    fs::write(
        mirror_dir.join("second-metadata"),
        serde_json::to_vec(&second_snapshot.metadata).unwrap(),
    )
    .unwrap();
    fs::write(mirror_dir.join("native"), b"native\npartial").unwrap();
    let mut files = Vec::new();
    let mut add = |name: &str, storage: &str, kind| {
        let bytes = fs::read(mirror_dir.join(storage)).unwrap();
        let hash = lower_hex(Sha256::digest(&bytes));
        files.push(ManifestFile {
            path: name.into(),
            sync_type: kind,
            inode: None,
            storage: storage.into(),
            len: bytes.len() as u64,
            sha256: (kind == SyncType::WholeFile).then(|| hash.clone()),
            chunk_hashes: if kind == SyncType::AppendLog {
                vec![hash]
            } else {
                vec![]
            },
            tail_sha256: None,
            page_size: None,
            page_hashes: vec![],
            patches: vec![],
        });
    };
    add(
        "git/second/metadata.json",
        "second-metadata",
        SyncType::WholeFile,
    );
    add("git/second/checkout.json", "checkout", SyncType::WholeFile);
    if second_snapshot.pack.is_some() {
        add("git/second/pack", "second-pack", SyncType::WholeFile);
    }
    add("git/metadata.json", "metadata", SyncType::WholeFile);
    add("git/checkout.json", "checkout", SyncType::WholeFile);
    if snapshot.pack.is_some() {
        add("git/pack", "pack", SyncType::WholeFile);
    }
    add(
        &format!("native/sessions/2026/08/09/rollout-{NATIVE}.jsonl"),
        "native",
        SyncType::AppendLog,
    );
    let manifest = Manifest {
        repositories_covered: vec![repository.id.clone(), "second".into()],
        primary_repository: None,
        files,
        worker_fields_ordinal: 0,
        trigger: "test".into(),
        git: GitCapture::Captured,
        git_ordinal: None,
        git_ordinals: Default::default(),
        retained_checkouts: Default::default(),
        git_capture_times: None,
        history_only: false,
        git_notices: vec![],
    };
    let archive = synthesize_mirror_archive(
        &mirror_dir,
        &manifest,
        spec.canonical_session,
        spec.session,
        spec.target,
        spec.bundle,
        vec![repository, second_repository],
        None,
        temp.path(),
    )
    .unwrap();
    let workspace = temp.path().join("restored");
    fs::create_dir_all(&workspace).unwrap();
    let primary = workspace.join("app");
    git(
        &workspace,
        &[
            "clone",
            "--no-checkout",
            origin.to_str().unwrap(),
            primary.to_str().unwrap(),
        ],
    );
    let second_target = workspace.join("second");
    git(
        &workspace,
        &[
            "clone",
            "--no-checkout",
            origin.to_str().unwrap(),
            second_target.to_str().unwrap(),
        ],
    );
    let home = temp.path().join("restored-home");
    restore_checkpoint(
        &CheckpointRestoreSpec {
            archive_path: archive.path.clone(),
            workspace_root: workspace,
            report_root: None,
            relay_root: temp.path().join("restored-relay"),
            harness_home: home.clone(),
            restore_repositories: true,
            restore_native: true,
            queue_policy: QueueRestorePolicy::Restore,
            primary_repository_root: Some(primary.clone()),
        },
        &SystemGit,
    )
    .unwrap();
    assert_eq!(git(&primary, &["rev-parse", "HEAD"]), expected);
    assert_eq!(git(&second_target, &["rev-parse", "HEAD"]), secondary_head);
    assert_eq!(
        fs::read(second_target.join("other")).unwrap(),
        b"second work"
    );
    assert_eq!(
        fs::read(home.join(format!("sessions/2026/08/09/rollout-{NATIVE}.jsonl"))).unwrap(),
        b"native\n"
    );
}
