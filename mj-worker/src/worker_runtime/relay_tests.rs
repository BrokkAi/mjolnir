use crate::test_support::{git, wait_for};
use std::collections::BTreeMap;
use std::path::{Path, PathBuf};
use std::sync::Arc;

use agent_client_protocol::schema::ProtocolVersion;
use agent_client_protocol::v1::schema::{
    AgentCapabilities, ContentBlock, ContentChunk, Implementation, SessionUpdate, TextContent,
};
use tokio::io::{AsyncBufReadExt, AsyncReadExt, AsyncWriteExt, BufReader};
use tokio::sync::mpsc;

use super::*;
use crate::acp::{CommandRequest, RuntimeEvent};
use crate::relay::{
    BackgroundWorkPolicy, DurableRelay, RELAY_EVENT_GENESIS_DIGEST, RELAY_PROTOCOL_VERSION,
    RelayCell, RelayCommand, RelayErrorCode, RelayExecutionState, RelayObservation,
    RelayProtocolError, RelayRequest, RelayRequestEnvelope, RelayResponseBody,
    RelayResponseEnvelope, RelayResponsePayload,
};
use mj_core::config::ExecutionPolicy;
use mj_core::elicitation::ElicitationResponse;
use mj_core::worker_launch::ProjectMemoryMcpDelivery;

const SESSION_ID: &str = "018f9dd2-a3b4-7c8d-9000-123456789abc";

async fn delegation_exchange(
    lines: &mut tokio::io::Lines<BufReader<tokio::net::unix::OwnedReadHalf>>,
    writer: &mut tokio::net::unix::OwnedWriteHalf,
    request: RelayRequest,
) -> RelayResponsePayload {
    let mut bytes = serde_json::to_vec(&RelayRequestEnvelope {
        request_id: "delegation-regression".into(),
        protocol_version: RELAY_PROTOCOL_VERSION,
        request,
    })
    .unwrap();
    bytes.push(b'\n');
    writer.write_all(&bytes).await.unwrap();
    let line = tokio::time::timeout(crate::test_support::IO_TIMEOUT, lines.next_line())
        .await
        .unwrap()
        .unwrap()
        .unwrap();
    assert!(line.len() < mj_core::relay::MAX_FRAME_BYTES);
    let response: RelayResponseEnvelope = serde_json::from_str(&line).unwrap();
    match response.body {
        RelayResponseBody::Ok { payload } => payload,
        body => panic!("delegation exchange failed: {body:?}"),
    }
}

async fn project_memory_transfer_exchange(
    lines: &mut tokio::io::Lines<BufReader<tokio::net::unix::OwnedReadHalf>>,
    writer: &mut tokio::net::unix::OwnedWriteHalf,
    request_id: &str,
    action: mj_core::relay::ProjectMemoryTransferAction,
) -> RelayResponseEnvelope {
    project_memory_transfer_exchange_at(lines, writer, request_id, RELAY_PROTOCOL_VERSION, action)
        .await
}

async fn project_memory_transfer_exchange_at(
    lines: &mut tokio::io::Lines<BufReader<tokio::net::unix::OwnedReadHalf>>,
    writer: &mut tokio::net::unix::OwnedWriteHalf,
    request_id: &str,
    protocol_version: u32,
    action: mj_core::relay::ProjectMemoryTransferAction,
) -> RelayResponseEnvelope {
    let request = RelayRequestEnvelope {
        request_id: request_id.into(),
        protocol_version,
        request: RelayRequest::ProjectMemoryTransfer { action },
    };
    let mut bytes = serde_json::to_vec(&request).unwrap();
    bytes.push(b'\n');
    assert!(bytes.len() <= mj_core::relay::MAX_FRAME_BYTES);
    writer.write_all(&bytes).await.unwrap();
    let line = tokio::time::timeout(crate::test_support::IO_TIMEOUT, lines.next_line())
        .await
        .unwrap()
        .unwrap()
        .unwrap();
    assert!(line.len() < mj_core::relay::MAX_FRAME_BYTES);
    serde_json::from_str(&line).unwrap()
}

async fn next_project_memory_transfer_exchange(
    lines: &mut tokio::io::Lines<BufReader<tokio::net::unix::OwnedReadHalf>>,
    writer: &mut tokio::net::unix::OwnedWriteHalf,
    sequence: &mut u64,
    action: mj_core::relay::ProjectMemoryTransferAction,
) -> RelayResponseEnvelope {
    let request_id = format!("project-memory-transfer-{}", *sequence);
    *sequence += 1;
    project_memory_transfer_exchange(lines, writer, &request_id, action).await
}

async fn upload_project_memory_bytes(
    lines: &mut tokio::io::Lines<BufReader<tokio::net::unix::OwnedReadHalf>>,
    writer: &mut tokio::net::unix::OwnedWriteHalf,
    sequence: &mut u64,
    bytes: &[u8],
    kind: mj_core::relay::ProjectMemoryUploadKind,
) -> RelayResponsePayload {
    use base64::Engine as _;
    use mj_core::relay::{
        ProjectMemoryTransferAction as Action, ProjectMemoryTransferResult as ResultKind,
    };

    let response = next_project_memory_transfer_exchange(
        lines,
        writer,
        sequence,
        Action::BeginUpload {
            kind,
            total_bytes: u64::try_from(bytes.len()).unwrap(),
        },
    )
    .await;
    let transfer_id = match response.body {
        RelayResponseBody::Ok {
            payload:
                RelayResponsePayload::ProjectMemoryTransfer {
                    result: ResultKind::UploadStarted { transfer_id },
                },
        } => transfer_id,
        body => panic!("project-memory upload did not start: {body:?}"),
    };
    let capacity = mj_core::relay::project_memory_transfer_request_chunk_bytes(
        RELAY_PROTOCOL_VERSION,
        "relay-ffffffffffffffff-18446744073709551615",
    )
    .unwrap();
    let mut offset = 0_u64;
    for chunk in bytes.chunks(capacity) {
        let response = next_project_memory_transfer_exchange(
            lines,
            writer,
            sequence,
            Action::AppendUpload {
                transfer_id,
                offset,
                chunk: base64::engine::general_purpose::STANDARD.encode(chunk),
            },
        )
        .await;
        let next_offset = match response.body {
            RelayResponseBody::Ok {
                payload:
                    RelayResponsePayload::ProjectMemoryTransfer {
                        result:
                            ResultKind::UploadProgress {
                                transfer_id: response_id,
                                next_offset,
                            },
                    },
            } => {
                assert_eq!(response_id, transfer_id);
                next_offset
            }
            body => panic!("project-memory upload page failed: {body:?}"),
        };
        offset = next_offset;
    }
    let response = next_project_memory_transfer_exchange(
        lines,
        writer,
        sequence,
        Action::CommitUpload { transfer_id },
    )
    .await;
    match response.body {
        RelayResponseBody::Ok { payload } => payload,
        body => panic!("project-memory upload commit failed: {body:?}"),
    }
}

fn incompressible_memory_text(length: usize) -> String {
    let mut state = 0x9e37_79b9_7f4a_7c15_u64;
    (0..length)
        .map(|_| {
            state ^= state << 13;
            state ^= state >> 7;
            state ^= state << 17;
            char::from(b'!' + (state % 90) as u8)
        })
        .collect()
}

fn project_memory_socket(
    relay: Arc<RelayCell>,
    endpoint: unix::ProjectMemoryEndpoint,
) -> (
    tokio::net::UnixStream,
    mj_core::runtime::JoinHandle<anyhow::Result<()>>,
) {
    let (server, client) = tokio::net::UnixStream::pair().unwrap();
    let (wake, _) = mpsc::channel(1);
    let task = mj_core::runtime::spawn(unix::serve_client_with_memory(
        server,
        relay,
        wake,
        test_credentials(),
        unix::ConnectionRuntime {
            project_memory: endpoint,
            ..Default::default()
        },
        fatal_reports().0,
    ));
    (client, task)
}

// Hard-won: 82e4c8a44: retained child reports made a healthy worker unreachable.
#[tokio::test]
async fn oversized_legacy_delegation_history_replays_only_completion_receipts() {
    use mj_core::subagent::{
        SubagentQueueChange, SubagentToolAction, SubagentToolRequest, SubagentToolResult,
    };
    let temp = tempfile::tempdir().unwrap();
    let root = temp.path();
    let results = (0..256)
        .map(|i| {
            let id = format!("historical-{i:03}");
            (
                id.clone(),
                SubagentToolResult {
                    request_id: id,
                    completed_at_ms: i,
                    is_error: false,
                    message: format!("historical report {}", "λ".repeat(18_000)),
                },
            )
        })
        .collect::<BTreeMap<_, _>>();
    let body = serde_json::to_vec(&serde_json::json!({"requests":{},"results":results})).unwrap();
    assert!(body.len() > mj_core::relay::MAX_FRAME_BYTES);
    std::fs::write(root.join("subagents.json"), body).unwrap();
    let endpoint = super::subagents::SubagentEndpoint::open(root).unwrap();
    assert!(
        std::fs::metadata(root.join("subagents.json"))
            .unwrap()
            .len()
            < 100_000
    );
    let relay = Arc::new(RelayCell::new(
        DurableRelay::open(root, SESSION_ID, "test").unwrap(),
    ));
    let (wake, _) = mpsc::channel(1);
    let (server, client) = tokio::net::UnixStream::pair().unwrap();
    let task = mj_core::runtime::spawn(unix::serve_client_with_memory(
        server,
        relay,
        wake,
        test_credentials(),
        unix::ConnectionRuntime {
            subagents: Some(endpoint.clone()),
            ..Default::default()
        },
        fatal_reports().0,
    ));
    let (reader, mut writer) = client.into_split();
    let mut lines = BufReader::new(reader).lines();
    let first = delegation_exchange(
        &mut lines,
        &mut writer,
        RelayRequest::PollSubagentQueue { acknowledged: None },
    )
    .await;
    let replay = delegation_exchange(
        &mut lines,
        &mut writer,
        RelayRequest::PollSubagentQueue { acknowledged: None },
    )
    .await;
    assert_eq!(
        first, replay,
        "a lost page acknowledgment must replay exactly"
    );
    let RelayResponsePayload::SubagentQueue { page } = first else {
        panic!("missing queue")
    };
    assert_eq!(page.changes.len(), 256);
    assert!(
        page.changes
            .iter()
            .all(|c| matches!(c, SubagentQueueChange::Completed(_)))
    );
    let next = delegation_exchange(
        &mut lines,
        &mut writer,
        RelayRequest::PollSubagentQueue {
            acknowledged: Some(page.sequence),
        },
    )
    .await;
    let RelayResponsePayload::SubagentQueue { page } = next else {
        panic!("missing queue")
    };
    assert!(
        page.changes.is_empty(),
        "unchanged polls must not retransmit history"
    );
    let request = SubagentToolRequest {
        originating_command_id: None,
        request_id: "pending-after-reconnect".into(),
        created_at_ms: 1000,
        action: SubagentToolAction::ListAgents,
    };
    endpoint.enqueue(request.clone()).unwrap();
    let next = delegation_exchange(
        &mut lines,
        &mut writer,
        RelayRequest::PollSubagentQueue {
            acknowledged: Some(page.sequence),
        },
    )
    .await;
    let RelayResponsePayload::SubagentQueue { page } = next else {
        panic!("missing queue")
    };
    assert_eq!(page.changes, [SubagentQueueChange::Request(request)]);
    assert!(matches!(
        delegation_exchange(&mut lines, &mut writer, RelayRequest::Status).await,
        RelayResponsePayload::Status(_)
    ));
    drop(writer);
    drop(lines);
    task.await.unwrap().unwrap();
    let reopened = super::subagents::SubagentEndpoint::open(root).unwrap();
    assert_eq!(
        reopened.snapshot().1.len(),
        256,
        "private reply bodies survive reopen"
    );
}

struct TestRuntimeEventSender(mpsc::Sender<RuntimeEvent>);

impl TestRuntimeEventSender {
    fn send(&self, event: RuntimeEvent) -> std::result::Result<(), ()> {
        self.0.try_send(event).map_err(|_| ())
    }
}

fn runtime_event_channel() -> (TestRuntimeEventSender, mpsc::Receiver<RuntimeEvent>) {
    let (sender, receiver) = mpsc::channel(unix::ACP_EVENT_CHANNEL_CAPACITY);
    (TestRuntimeEventSender(sender), receiver)
}

/// Protocol fixtures have no classifier. Verdict fixtures supply their own
/// local HTTP endpoint instead of resolving the host's default service.
async fn run_relay_coordinator(
    relay: Arc<RelayCell>,
    events: mpsc::Receiver<RuntimeEvent>,
    wakes: mpsc::Receiver<()>,
    commands: mpsc::Sender<CommandRequest>,
) -> anyhow::Result<()> {
    let (shell_events, _shell_events_rx) = mpsc::channel(1);
    let shells = crate::user_shell::UserShellRegistry::new(
        std::env::current_dir()?,
        BTreeMap::new(),
        shell_events,
    );
    unix::run_relay_coordinator_with_verdict(
        relay, events, wakes, commands, shells, None, None, None,
    )
    .await
}

fn fatal_reports() -> (mpsc::Sender<anyhow::Error>, mpsc::Receiver<anyhow::Error>) {
    mpsc::channel(1)
}

pub(crate) use crate::test_support::launch_config;

async fn expect_daemon_launch_failure(root: &Path, config: WorkerLaunchConfig) {
    let daemon = mj_core::runtime::spawn(unix::run_daemon(root.to_owned(), config));
    let observed = tokio::time::timeout(crate::test_support::IO_TIMEOUT, async {
        loop {
            if daemon.is_finished() {
                break false;
            }
            let failure_recorded = std::fs::read(root.join(WORKER_STARTUP_FILE))
                .ok()
                .and_then(|bytes| serde_json::from_slice::<serde_json::Value>(&bytes).ok())
                .is_some_and(|record| record["failure"].is_object());
            if failure_recorded {
                break true;
            }
            tokio::time::sleep(std::time::Duration::from_millis(10)).await;
        }
    })
    .await;
    match observed {
        Ok(true) => {
            daemon.abort();
            assert!(daemon.await.unwrap_err().is_cancelled());
        }
        Ok(false) => {
            daemon
                .await
                .expect("worker task panicked")
                .expect_err("the fixture cannot start an ACP supervisor");
        }
        Err(_) => {
            daemon.abort();
            let _ = daemon.await;
            let startup = std::fs::read_to_string(root.join(WORKER_STARTUP_FILE))
                .unwrap_or_else(|error| format!("cannot read startup record: {error}"));
            panic!("fixture worker did not report its launch failure; startup record: {startup}");
        }
    }
}

fn stub_runtime_bridge(root: &Path) -> PathBuf {
    use std::os::unix::fs::PermissionsExt;
    let path = root.join("stub-bridge");
    std::fs::write(&path, "#!/bin/sh\nexit 1\n").unwrap();
    std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o755)).unwrap();
    path
}

#[tokio::test]
async fn harness_launch_records_the_profile_temp_dir_relative_to_its_workspace() {
    let temp = tempfile::tempdir().unwrap();
    let root = temp.path().join("worker");
    let workspace = temp.path().join("workspace");
    let relative = format!(
        "harness-temp-{} ",
        temp.path().file_name().unwrap().to_str().unwrap()
    );
    let expected = workspace.join(&relative);
    std::fs::create_dir_all(&expected).unwrap();
    let login = mj_harness_install::login_environment::resolve()
        .await
        .unwrap();
    assert_ne!(login.get("TMPDIR"), Some(&relative));

    let mut config = launch_config(temp.path().join("profile").to_str().unwrap());
    config.cwd = workspace;
    config.bridge_command = stub_runtime_bridge(temp.path());
    config.harness_runtime = mj_core::worker_launch::HarnessRuntimePolicy::Image;
    config.environment.insert("TMPDIR".into(), relative);
    expect_daemon_launch_failure(&root, config).await;

    assert!(expected.is_absolute());
    assert_eq!(
        std::fs::read(root.join("session-temp-dir")).unwrap(),
        expected.to_str().unwrap().as_bytes()
    );
}

fn git_repository(temp: &tempfile::TempDir) -> PathBuf {
    let repository = temp.path().join("repository");
    std::fs::create_dir(&repository).unwrap();
    git(&repository, &["init", "-q", "-b", "main"]);
    git(&repository, &["config", "user.name", "Hel Test"]);
    git(&repository, &["config", "user.email", "hel@example.test"]);
    std::fs::write(repository.join("tracked.rs"), "fn main() {}\n").unwrap();
    git(&repository, &["add", "."]);
    git(&repository, &["commit", "-qm", "base"]);
    repository
}

fn test_credentials() -> std::result::Result<CredentialEndpoint, String> {
    credential_endpoint(&launch_config("/profile"))
}

fn codex_credentials(last_refresh: &str) -> Vec<u8> {
    serde_json::to_vec(&serde_json::json!({
        "auth_mode": "chatgpt",
        "tokens": { "access_token": "access", "refresh_token": "refresh" },
        "last_refresh": last_refresh,
    }))
    .unwrap()
}

fn install_request(bytes: &[u8]) -> RelayRequest {
    use base64::Engine as _;
    RelayRequest::InstallCredentials {
        data: base64::engine::general_purpose::STANDARD.encode(bytes),
    }
}

async fn credential_request(
    endpoint: &CredentialEndpoint,
    request: RelayRequest,
) -> anyhow::Result<RelayResponsePayload> {
    let response = unix::credential_response(
        RelayRequestEnvelope {
            request_id: "credential-request-test".into(),
            protocol_version: RELAY_PROTOCOL_VERSION,
            request,
        },
        &Ok(endpoint.clone()),
        &endpoint.home,
        &Default::default(),
    )
    .await;
    match response.body {
        RelayResponseBody::Ok { payload } => Ok(payload),
        RelayResponseBody::Error { error } => anyhow::bail!("{}", error.message),
    }
}

fn skills_install_request(bytes: &[u8]) -> RelayRequest {
    use base64::Engine as _;
    RelayRequest::InstallSkills {
        data: base64::engine::general_purpose::STANDARD.encode(bytes),
    }
}

fn skills_state_of(payload: RelayResponsePayload) -> mj_core::skills::SkillsSyncState {
    let RelayResponsePayload::SkillsState {
        present,
        fingerprint,
    } = payload
    else {
        panic!("expected a skills state payload, got {payload:?}");
    };
    mj_core::skills::SkillsSyncState {
        present,
        fingerprint,
    }
}

#[test]
fn github_cli_wrapper_reads_each_live_token_and_clears_stale_environment() {
    let worker = tempfile::tempdir().unwrap();
    let real = tempfile::tempdir().unwrap();
    let real_bin = real.path().join("bin");
    std::fs::create_dir(&real_bin).unwrap();
    mj_core::test_hooks::install_fake_command(
        &real_bin,
        "gh",
        "#!/bin/sh\nprintf '%s|%s\\n' \"${GH_TOKEN-unset}\" \"${GITHUB_TOKEN-unset}\"\n",
    );

    let mut environment = BTreeMap::from([(
        "PATH".into(),
        format!("{}:/usr/bin:/bin", real_bin.display()),
    )]);
    unix::configure_github_cli(worker.path(), &mut environment, None, None, false).unwrap();
    let token_path = worker.path().join("github-token");
    mj_core::credentials::remove_github_token(&token_path).unwrap();

    let invoke = |expected_token: Option<&str>| {
        match expected_token {
            Some(token) => {
                mj_core::credentials::write_github_token(&token_path, token.as_bytes()).unwrap();
            }
            None => mj_core::credentials::remove_github_token(&token_path).unwrap(),
        }
        let mut command = std::process::Command::new(worker.path().join("bin/gh"));
        command
            .env_clear()
            .env("PATH", environment.get("PATH").unwrap())
            .env("GH_TOKEN", "stale-token")
            .env("GITHUB_TOKEN", "also-stale");
        let output = mj_core::subprocess::run_with_input(&mut command, &[]).unwrap();
        assert!(
            output.status.success(),
            "{}",
            String::from_utf8_lossy(&output.stderr)
        );
        String::from_utf8(output.stdout).unwrap()
    };

    assert_eq!(invoke(Some("first-token")), "first-token|unset\n");
    assert_eq!(invoke(Some("rotated-token")), "rotated-token|unset\n");
    assert_eq!(invoke(None), "unset|unset\n");
}

// Hard-won: a4c6fe269: URL-specific repository auth outranked a host-level reset.
#[test]
fn credential_free_git_and_gh_do_not_recover_host_or_refreshed_credentials() {
    let directory = tempfile::tempdir().unwrap();
    let worker = directory.path().join("worker");
    let home = directory.path().join("home");
    let project = directory.path().join("project");
    for path in [&worker, &home, &project, &home.join(".config/gh")] {
        std::fs::create_dir_all(path).unwrap();
    }
    git(&project, &["init", "-q"]);
    let original_git = "[user]\nname = Isolated Author\nemail = author@example.invalid\n[credential \"https://github.com\"]\nhelper = \"!f() { echo username=host-user; echo password=host-secret; }; f\"\n[http \"https://github.com\"]\nextraheader = Authorization: host-secret\n[url \"git@github.com:\"]\ninsteadOf = https://github.com/\n";
    std::fs::write(home.join(".gitconfig"), original_git).unwrap();
    let original_gh =
        "github.com:\n    oauth_token: host-secret\n    user: host-user\n    git_protocol: https\n";
    std::fs::write(home.join(".config/gh/hosts.yml"), original_gh).unwrap();
    git(
        &project,
        &[
            "config",
            "credential.https://github.com.helper",
            "!f() { echo username=repo-user; echo password=repo-secret; }; f",
        ],
    );
    git(
        &project,
        &[
            "config",
            "credential.https://github.com/org/repo.helper",
            "!f() { echo username=repo-user; echo password=scoped-secret; }; f",
        ],
    );
    git(
        &project,
        &[
            "config",
            "http.https://github.com/org/repo.extraheader",
            "Authorization: scoped-secret",
        ],
    );
    let login_hook = home.join("login-hook");
    std::fs::write(
        &login_hook,
        "export GH_TOKEN=login-secret GITHUB_TOKEN=login-secret\n",
    )
    .unwrap();
    std::fs::create_dir_all(home.join(".ssh")).unwrap();
    let ssh_config = home.join(".ssh/config");
    std::fs::write(&ssh_config, "Host github-work\n    HostName github.com\n    PubkeyAuthentication yes\n    ControlMaster auto\n    ControlPath /existing-authenticated-socket\nHost internal-work\n    HostName internal.example.invalid\n    PubkeyAuthentication yes\n").unwrap();
    let parent = directory.path().join("parent-worker");
    std::fs::create_dir_all(&parent).unwrap();
    let mut parent_environment = BTreeMap::from([("PATH".into(), std::env::var("PATH").unwrap())]);
    unix::configure_github_cli(&parent, &mut parent_environment, Some(&home), None, false).unwrap();
    mj_core::credentials::write_github_token(&parent.join("github-token"), b"parent-secret")
        .unwrap();
    let mut environment = BTreeMap::from([
        ("PATH".into(), parent_environment["PATH"].clone()),
        ("HOME".into(), home.to_string_lossy().into_owned()),
        (
            "XDG_CONFIG_HOME".into(),
            home.join(".config").to_string_lossy().into_owned(),
        ),
        (
            "GIT_CONFIG_GLOBAL".into(),
            home.join(".gitconfig").to_string_lossy().into_owned(),
        ),
        ("BASH_ENV".into(), login_hook.to_string_lossy().into_owned()),
        ("GH_TOKEN".into(), "stale-secret".into()),
        ("GITHUB_TOKEN".into(), "stale-secret".into()),
    ]);
    mj_core::credentials::write_github_token(&worker.join("github-token"), b"stale-secret")
        .unwrap();
    for _ in 0..2 {
        unix::configure_github_cli(&worker, &mut environment, Some(&home), None, true).unwrap();
        assert!(!worker.join("github-token").exists());
        assert!(!environment.contains_key("GH_TOKEN"));
        assert!(!environment.contains_key("GITHUB_TOKEN"));
        let invoke = |program: &str, args: &[&str], input: &[u8]| {
            let mut command = std::process::Command::new(program);
            command
                .args(args)
                .env_clear()
                .envs(&environment)
                .current_dir(directory.path());
            mj_core::subprocess::run_with_input(&mut command, input).unwrap()
        };
        let git = invoke(
            "git",
            &["-C", project.to_str().unwrap(), "credential", "fill"],
            b"protocol=https\nhost=github.com\npath=org/repo\n\n",
        );
        assert!(
            !git.status.success(),
            "Git must not recover a host or repository credential"
        );
        let gh = invoke("gh", &["auth", "token", "--hostname", "github.com"], &[]);
        assert!(!gh.status.success(), "gh must not recover the host login");
        let header = invoke(
            "git",
            &[
                "-C",
                project.to_str().unwrap(),
                "config",
                "--get-urlmatch",
                "http.extraheader",
                "https://github.com/org/repo",
            ],
            &[],
        );
        assert!(header.status.success());
        assert!(header.stdout.iter().all(u8::is_ascii_whitespace));
        let author = invoke("git", &["config", "user.name"], &[]);
        assert_eq!(
            String::from_utf8(author.stdout).unwrap().trim(),
            "Isolated Author"
        );
        for (alias, pubkey) in [
            ("github-work", ["no", "false"]),
            ("internal-work", ["yes", "true"]),
        ] {
            let ssh = invoke(
                worker.join("bin/git-ssh").to_str().unwrap(),
                &["-G", "-F", ssh_config.to_str().unwrap(), alias],
                &[],
            );
            assert!(ssh.status.success());
            let settings = String::from_utf8(ssh.stdout).unwrap();
            let setting = settings
                .lines()
                .find(|line| line.starts_with("pubkeyauthentication "))
                .unwrap();
            assert!(
                pubkey.contains(&setting.split_whitespace().nth(1).unwrap()),
                "{setting}"
            );
            if alias == "github-work" {
                assert!(
                    settings
                        .lines()
                        .all(|line| !line.contains("/existing-authenticated-socket"))
                );
            }
        }
        let shell = invoke(
            "bash",
            &[
                "-c",
                "printf '%s|%s' \"${GH_TOKEN-unset}\" \"${GITHUB_TOKEN-unset}\"",
            ],
            &[],
        );
        assert!(shell.status.success());
        assert_eq!(shell.stdout, b"unset|unset");
    }
    let mut launch = launch_config(&worker.to_string_lossy());
    launch.no_github_credentials = true;
    let endpoint = credential_endpoint(&launch).unwrap();
    let error = unix::apply_credential_request(
        &endpoint,
        &RelayRequest::InstallGithubToken {
            data: "bmV3LXNlY3JldA==".into(),
        },
    )
    .unwrap_err();
    assert!(error.to_string().contains("disabled"));
    assert!(!worker.join("github-token").exists());
    assert_eq!(
        std::fs::read_to_string(home.join(".gitconfig")).unwrap(),
        original_git
    );
    assert_eq!(
        std::fs::read_to_string(home.join(".config/gh/hosts.yml")).unwrap(),
        original_gh
    );
}

#[test]
fn slopcop_wrapper_exports_each_live_login() {
    use mj_core::slopcop::SlopcopLogin;

    let worker = tempfile::tempdir().unwrap();
    let home = tempfile::tempdir().unwrap();
    let real = tempfile::tempdir().unwrap();
    let real_bin = real.path().join("bin");
    std::fs::create_dir(&real_bin).unwrap();
    mj_core::test_hooks::install_fake_command(
        &real_bin,
        "slopcop",
        "#!/bin/sh\nprintf '%s|%s|%s\\n' \"${SLOPCOP_TOKEN-unset}\" \"${SLOPCOP_SERVICE-unset}\" \"$*\"\n",
    );
    let mut environment = BTreeMap::from([(
        "PATH".into(),
        format!("{}:/usr/bin:/bin", real_bin.display()),
    )]);
    unix::configure_github_cli(worker.path(), &mut environment, None, None, false).unwrap();
    let login_path = home.path().join(mj_core::slopcop::LOGIN_FILE);
    unix::configure_slopcop_cli(worker.path(), &login_path).unwrap();

    let invoke = || {
        let mut command = std::process::Command::new(worker.path().join("bin/slopcop"));
        command
            .args(["check", "--format", "json"])
            .env_clear()
            .env("PATH", environment.get("PATH").unwrap())
            .env("SLOPCOP_TOKEN", "session-token");
        let output = mj_core::subprocess::run_with_input(&mut command, &[]).unwrap();
        assert!(
            output.status.success(),
            "{}",
            String::from_utf8_lossy(&output.stderr)
        );
        String::from_utf8(output.stdout).unwrap()
    };

    // With no synced login, the session's own environment applies.
    assert_eq!(invoke(), "session-token|unset|check --format json\n");
    // Credential sync replaces the file under a running session; every
    // invocation reads the current one.
    for (login, expected) in [
        (
            SlopcopLogin::new("first-token", Some("https://slopcop.example")).unwrap(),
            "first-token|https://slopcop.example|check --format json\n",
        ),
        (
            SlopcopLogin::new("rotated-token", None).unwrap(),
            "rotated-token|unset|check --format json\n",
        ),
    ] {
        mj_core::slopcop::write_login(&login_path, &login.encode()).unwrap();
        assert_eq!(invoke(), expected);
    }
    mj_core::slopcop::remove_login(&login_path).unwrap();
    assert_eq!(invoke(), "session-token|unset|check --format json\n");
}

// Hard-won: 50963cae: a harness scrubbed credential-shaped Git config names and broke every Git command.
#[test]
fn git_helpers_survive_harness_login_shells_and_credential_shaped_name_scrubs() {
    let worker = tempfile::tempdir().unwrap();
    let home = tempfile::tempdir().unwrap();
    let real = tempfile::tempdir().unwrap();
    let real_bin = real.path().join("bin");
    std::fs::create_dir(&real_bin).unwrap();
    mj_core::test_hooks::install_fake_command(
        &real_bin,
        "gh",
        r#"#!/bin/sh
if [ "${1-}" = auth ] && [ "${2-}" = git-credential ]; then
    cat >/dev/null
    if [ "${3-}" = get ]; then
        printf 'username=x-access-token\npassword=%s\n' "${GH_TOKEN-unset}"
    fi
else
    printf '%s|%s\n' "${GH_TOKEN-unset}" "${GITHUB_TOKEN-unset}"
fi
"#,
    );

    let original_bash_env = home.path().join("original-bash-env");
    std::fs::write(&original_bash_env, b"export ORIGINAL_BASH_ENV=preserved\n").unwrap();
    // The session user's own global configuration must keep working, and its
    // credential helper must lose to the worker's absolute wrapper.
    std::fs::write(
        home.path().join(".gitconfig"),
        b"[user]\n\tname = Home User\n[credential \"https://github.com\"]\n\thelper = decoy\n",
    )
    .unwrap();
    std::fs::write(
        home.path().join(".bash_profile"),
        format!(
            "PATH={}:{}\nexport PATH\n",
            real_bin.display(),
            "/usr/bin:/bin"
        ),
    )
    .unwrap();

    let mut environment = BTreeMap::from([
        (
            "PATH".into(),
            format!("{}:/usr/bin:/bin", real_bin.display()),
        ),
        ("HOME".into(), home.path().to_string_lossy().into_owned()),
        (
            "BASH_ENV".into(),
            original_bash_env.to_string_lossy().into_owned(),
        ),
        ("GIT_CONFIG_COUNT".into(), "1".into()),
        ("GIT_CONFIG_KEY_0".into(), "user.email".into()),
        ("GIT_CONFIG_VALUE_0".into(), "harness@example.test".into()),
    ]);
    unix::configure_github_cli(worker.path(), &mut environment, None, None, false).unwrap();
    let configured_once = environment.clone();
    unix::configure_github_cli(worker.path(), &mut environment, None, None, false).unwrap();
    assert_eq!(environment, configured_once);

    // Git settings reach the harness through one worker-owned file, not
    // through a count whose credential-shaped key names a harness may drop.
    let git_config_path = worker
        .path()
        .join("gitconfig")
        .to_string_lossy()
        .into_owned();
    assert_eq!(environment.get("GIT_CONFIG_GLOBAL"), Some(&git_config_path));
    assert!(
        !environment.keys().any(|name| name == "GIT_CONFIG_COUNT"
            || name.starts_with("GIT_CONFIG_KEY_")
            || name.starts_with("GIT_CONFIG_VALUE_")),
        "{environment:?}"
    );
    mj_core::credentials::write_github_token(
        &worker.path().join("github-token"),
        b"synchronized-test-token",
    )
    .unwrap();

    let mut direct = std::process::Command::new("/bin/bash");
    direct
        .args([
            "-lc",
            "printf '%s|%s\\n' \"$(command -v gh)\" \"${ORIGINAL_BASH_ENV-unset}\"; gh auth status",
        ])
        .env_clear()
        .envs(&environment);
    let output = mj_core::subprocess::run_with_input(&mut direct, &[]).unwrap();
    assert!(
        output.status.success(),
        "{}",
        String::from_utf8_lossy(&output.stderr)
    );
    assert_eq!(
        String::from_utf8(output.stdout).unwrap(),
        format!(
            "{}|preserved\nsynchronized-test-token|unset\n",
            worker.path().join("bin/gh").display()
        )
    );

    // Run outside any repository: repository-local settings would otherwise
    // answer for the configuration under test.
    let run_with = |environment: &BTreeMap<String, String>, script: &str| {
        let mut command = std::process::Command::new("/bin/bash");
        command
            .args(["-lc", script])
            .current_dir(home.path())
            .env_clear()
            .envs(environment);
        let output = mj_core::subprocess::run_with_input(&mut command, &[]).unwrap();
        assert!(
            output.status.success(),
            "{}",
            String::from_utf8_lossy(&output.stderr)
        );
        String::from_utf8(output.stdout).unwrap()
    };
    const IDENTITY: &str =
        "printf '%s|%s\\n' \"$(git config --get user.name)\" \"$(git config --get user.email)\"";
    const CREDENTIALS: &str =
        "printf 'protocol=https\\nhost=github.com\\n\\n' | git credential fill";

    // The included home file supplies the name, the inherited entry supplies
    // the email, and the worker's wrapper outranks the home helper.
    assert_eq!(
        run_with(&environment, IDENTITY),
        "Home User|harness@example.test\n"
    );
    let filled = run_with(&environment, CREDENTIALS);
    assert!(filled.contains("username=x-access-token\n"), "{filled}");
    assert!(
        filled.contains("password=synchronized-test-token\n"),
        "{filled}"
    );

    // A harness may spawn each tool with the parent environment scrubbed of
    // every name matching `KEY|PASSWORD|SECRET|TOKEN`. That drops
    // `GIT_CONFIG_KEY_*` while keeping `GIT_CONFIG_COUNT`, which left every git
    // command in the session failing with "missing config key GIT_CONFIG_KEY_0".
    let scrubbed: BTreeMap<String, String> = environment
        .iter()
        .filter(|(name, _)| {
            let upper = name.to_ascii_uppercase();
            !["KEY", "PASSWORD", "SECRET", "TOKEN"]
                .iter()
                .any(|shape| upper.contains(shape))
        })
        .map(|(name, value)| (name.clone(), value.clone()))
        .collect();
    assert_eq!(
        run_with(&scrubbed, IDENTITY),
        "Home User|harness@example.test\n"
    );
    let filled = run_with(&scrubbed, CREDENTIALS);
    assert!(filled.contains("username=x-access-token\n"), "{filled}");
    assert!(
        filled.contains("password=synchronized-test-token\n"),
        "{filled}"
    );
}

/// A worker installs a tree sent in either archive format: a current
/// controller sends it compressed, and the uncompressed format is the one
/// every earlier release wrote.
#[test]
fn install_skills_replaces_the_session_tree_and_reports_the_new_state() {
    use mj_core::skills::SkillsArchiveFormat;

    let canonical = tempfile::tempdir().unwrap();
    std::fs::create_dir_all(canonical.path().join("skills/review")).unwrap();
    std::fs::write(canonical.path().join("skills/review/SKILL.md"), b"v1").unwrap();
    let archive = mj_core::skills::collect_skills(HarnessKind::Codex, canonical.path()).unwrap();

    for format in [SkillsArchiveFormat::Plain, SkillsArchiveFormat::Gzip] {
        let home = tempfile::tempdir().unwrap();
        std::fs::create_dir_all(home.path().join("skills/stale")).unwrap();
        std::fs::write(home.path().join("skills/stale/SKILL.md"), b"old").unwrap();
        let endpoint = credential_endpoint(&launch_config(&home.path().to_string_lossy())).unwrap();

        let state = skills_state_of(
            unix::apply_credential_request(
                &endpoint,
                &skills_install_request(&archive.encode(format)),
            )
            .unwrap(),
        );
        assert_eq!(state, archive.state(), "{format:?}");
        assert_eq!(
            std::fs::read(home.path().join("skills/review/SKILL.md")).unwrap(),
            b"v1",
            "{format:?}"
        );
        assert!(!home.path().join("skills/stale").exists(), "{format:?}");

        let empty = mj_core::skills::SkillsArchive::default();
        let state = skills_state_of(
            unix::apply_credential_request(
                &endpoint,
                &skills_install_request(&empty.encode(format)),
            )
            .unwrap(),
        );
        assert!(!state.present, "{format:?}");
        assert!(!home.path().join("skills").exists(), "{format:?}");
    }
}

#[test]
fn install_skills_rejects_garbage_and_leaves_the_tree_untouched() {
    let home = tempfile::tempdir().unwrap();
    std::fs::create_dir_all(home.path().join("skills")).unwrap();
    std::fs::write(home.path().join("skills/keep.md"), b"keep").unwrap();
    let endpoint = credential_endpoint(&launch_config(&home.path().to_string_lossy())).unwrap();

    let error = unix::apply_credential_request(
        &endpoint,
        &skills_install_request(b"garbage-with-enough-length"),
    )
    .unwrap_err();
    assert!(format!("{error:#}").contains("magic"), "{error:#}");
    assert_eq!(
        std::fs::read(home.path().join("skills/keep.md")).unwrap(),
        b"keep"
    );
}

// Hard-won: #1385: isolated Bedrock workers never received the host AWS credentials.
// Hard-won: #1390: worker upgrades synced credential JSON without its process-provider configuration.
#[tokio::test]
async fn credential_exchange_stays_on_the_connection_and_out_of_relay_state() {
    use base64::Engine as _;

    let temp = tempfile::tempdir().unwrap();
    let relay_root = temp.path().join("relay");
    let relay = Arc::new(RelayCell::new(
        DurableRelay::open(&relay_root, SESSION_ID, "1.0.0").unwrap(),
    ));
    let endpoint = credential_endpoint(&launch_config(&temp.path().to_string_lossy())).unwrap();
    let (wake_tx, _wake_rx) = mpsc::channel(1);
    let (server, client) = tokio::net::UnixStream::pair().unwrap();
    let server_task = mj_core::runtime::spawn(unix::serve_client(
        server,
        relay.clone(),
        wake_tx,
        Ok(endpoint),
        None,
        fatal_reports().0,
    ));
    let (reader, mut writer) = client.into_split();
    let mut lines = BufReader::new(reader).lines();
    let bytes = codex_credentials("2026-08-05T02:51:00.864587231Z");
    let request = RelayRequestEnvelope {
        request_id: "install-credentials".into(),
        protocol_version: RELAY_PROTOCOL_VERSION,
        request: install_request(&bytes),
    };
    let mut encoded = serde_json::to_vec(&request).unwrap();
    encoded.push(b'\n');
    writer.write_all(&encoded).await.unwrap();

    let response: RelayResponseEnvelope =
        serde_json::from_str(&lines.next_line().await.unwrap().unwrap()).unwrap();
    let RelayResponseBody::Ok {
        payload:
            RelayResponsePayload::CredentialState {
                present,
                fingerprint,
                freshness_epoch_ms,
            },
    } = response.body
    else {
        panic!("credential install failed: {:?}", response.body);
    };
    assert!(present);
    assert_eq!(
        fingerprint,
        mj_core::credentials::credential_fingerprint(&bytes)
    );
    assert_eq!(freshness_epoch_ms, Some(1_785_898_260_864));
    assert_eq!(std::fs::read(temp.path().join("auth.json")).unwrap(), bytes);

    let read = RelayRequestEnvelope {
        request_id: "read-credentials".into(),
        protocol_version: RELAY_PROTOCOL_VERSION,
        request: RelayRequest::ReadCredentials,
    };
    let mut encoded = serde_json::to_vec(&read).unwrap();
    encoded.push(b'\n');
    writer.write_all(&encoded).await.unwrap();
    let response: RelayResponseEnvelope =
        serde_json::from_str(&lines.next_line().await.unwrap().unwrap()).unwrap();
    let RelayResponseBody::Ok {
        payload: RelayResponsePayload::Credentials { data },
    } = response.body
    else {
        panic!("credential read failed: {:?}", response.body);
    };
    assert_eq!(
        base64::engine::general_purpose::STANDARD
            .decode(data.as_bytes())
            .unwrap(),
        bytes
    );

    // Exercise the connection-only AWS route with enough data to cross a
    // pipe buffer, then renew it without restarting the running worker.
    for generation in ["initial", "renewed"] {
        let credentials = mj_core::aws_credentials::AwsCredentials::from_export(
            "bedrock",
            &serde_json::to_vec(&serde_json::json!({
                "Version": 1,
                "AccessKeyId": format!("key-{generation}"),
                "SecretAccessKey": format!("secret-{generation}"),
                "SessionToken": "s".repeat(70_000),
                "Expiration": "2099-01-01T00:00:00Z",
            }))
            .unwrap(),
        )
        .unwrap();
        let aws_bytes = credentials.encode().unwrap();
        for request in [
            RelayRequest::InstallAwsCredentials {
                data: base64::engine::general_purpose::STANDARD.encode(&aws_bytes),
                scope: None,
            },
            RelayRequest::AwsCredentialsState,
        ] {
            let envelope = RelayRequestEnvelope {
                request_id: format!("aws-{generation}"),
                protocol_version: RELAY_PROTOCOL_VERSION,
                request,
            };
            let mut frame = serde_json::to_vec(&envelope).unwrap();
            frame.push(b'\n');
            writer.write_all(&frame).await.unwrap();
            let response: RelayResponseEnvelope =
                serde_json::from_str(&lines.next_line().await.unwrap().unwrap()).unwrap();
            let RelayResponseBody::Ok {
                payload:
                    RelayResponsePayload::CredentialState {
                        present,
                        fingerprint,
                        ..
                    },
            } = response.body
            else {
                panic!("AWS credential request failed: {:?}", response.body);
            };
            assert!(present);
            assert_eq!(
                fingerprint,
                mj_core::credentials::credential_fingerprint(&aws_bytes)
            );
        }
        let path = temp
            .path()
            .join(mj_core::aws_credentials::SHARED_CREDENTIALS_FILE);
        assert_eq!(std::fs::read(&path).unwrap(), aws_bytes);
        use std::os::unix::fs::PermissionsExt;
        assert_eq!(
            std::fs::metadata(path).unwrap().permissions().mode() & 0o777,
            0o600
        );

        // An upgraded worker can have the same credentials as the host but
        // lack the files its new launch environment tells the SDK to read.
        // Both missing and inconsistent provider files must trigger repair.
        for (name, replacement) in [
            ("aws-config", None),
            ("aws-empty-credentials", None),
            ("aws-config", Some("[profile wrong]\n")),
            ("aws-empty-credentials", Some("[default]\n")),
        ] {
            let path = temp.path().join(name);
            if let Some(bytes) = replacement {
                std::fs::write(&path, bytes).unwrap();
            } else {
                std::fs::remove_file(&path).unwrap();
            }
            let state =
                delegation_exchange(&mut lines, &mut writer, RelayRequest::AwsCredentialsState)
                    .await;
            assert!(matches!(
                state,
                RelayResponsePayload::CredentialState { present: false, .. }
            ));
            let installed = delegation_exchange(
                &mut lines,
                &mut writer,
                RelayRequest::InstallAwsCredentials {
                    data: base64::engine::general_purpose::STANDARD.encode(&aws_bytes),
                    scope: None,
                },
            )
            .await;
            let state =
                delegation_exchange(&mut lines, &mut writer, RelayRequest::AwsCredentialsState)
                    .await;
            assert_eq!(installed, state);
            assert!(matches!(
                state,
                RelayResponsePayload::CredentialState { present: true, .. }
            ));
            for name in ["aws-config", "aws-empty-credentials"] {
                assert_eq!(
                    std::fs::metadata(temp.path().join(name))
                        .unwrap()
                        .permissions()
                        .mode()
                        & 0o777,
                    0o600
                );
            }
            assert_eq!(
                std::fs::read(temp.path().join("aws-config")).unwrap(),
                credentials.configuration(temp.path()).unwrap()
            );
            assert!(
                std::fs::read(temp.path().join("aws-empty-credentials"))
                    .unwrap()
                    .is_empty()
            );
        }
    }

    // Credentials Mjolnir issued carry a scope the worker keeps beside the
    // secret and reports; it describes only the secret it was written with.
    let scope = mj_core::aws_credentials::AwsCredentialScope {
        role_arn: "arn:aws:iam::123456789012:role/mj-bedrock".into(),
        role_session_name: "mj-0123456789abcdef0123456789abcdef".into(),
        session_policy_fingerprint: "policy".into(),
        source_identity: None,
        expires_at_epoch_millis: 4_070_908_800_000,
        tag: "tag".into(),
    };
    let scoped_credentials =
        |key: &str, scope: Option<&mj_core::aws_credentials::AwsCredentialScope>| {
            let credentials = mj_core::aws_credentials::AwsCredentials::from_export(
                "bedrock",
                &serde_json::to_vec(&serde_json::json!({
                    "Version": 1, "AccessKeyId": key, "SecretAccessKey": "secret",
                    "SessionToken": "token", "Expiration": "2099-01-01T00:00:00Z",
                }))
                .unwrap(),
            )
            .unwrap()
            .with_scope(scope.cloned());
            base64::engine::general_purpose::STANDARD.encode(credentials.encode().unwrap())
        };
    for (key, recorded, expected) in [
        ("issued", Some(&scope), Some(scope.clone())),
        ("host-own", None, None),
    ] {
        delegation_exchange(
            &mut lines,
            &mut writer,
            RelayRequest::InstallAwsCredentials {
                data: scoped_credentials(key, recorded),
                scope: recorded.cloned(),
            },
        )
        .await;
        let reported =
            delegation_exchange(&mut lines, &mut writer, RelayRequest::AwsCredentialsScope).await;
        assert!(
            matches!(&reported, RelayResponsePayload::AwsCredentialsScope { scope, .. } if *scope == expected),
            "{key}: {reported:?}"
        );
    }
    // A record never vouches for a different secret.
    delegation_exchange(
        &mut lines,
        &mut writer,
        RelayRequest::InstallAwsCredentials {
            data: scoped_credentials("issued", Some(&scope)),
            scope: Some(scope.clone()),
        },
    )
    .await;
    let secret = temp
        .path()
        .join(mj_core::aws_credentials::SHARED_CREDENTIALS_FILE);
    std::fs::write(
        &secret,
        String::from_utf8(std::fs::read(&secret).unwrap())
            .unwrap()
            .replace("issued", "swapped"),
    )
    .unwrap();
    let reported =
        delegation_exchange(&mut lines, &mut writer, RelayRequest::AwsCredentialsScope).await;
    assert!(matches!(
        reported,
        RelayResponsePayload::AwsCredentialsScope { scope: None, .. }
    ));

    // Withdrawing the credentials deletes the secret file, reports them absent
    // and leaves the way open to install again.
    let removed =
        delegation_exchange(&mut lines, &mut writer, RelayRequest::RemoveAwsCredentials).await;
    assert!(matches!(
        removed,
        RelayResponsePayload::CredentialState { present: false, .. }
    ));
    assert!(
        !temp
            .path()
            .join(mj_core::aws_credentials::SHARED_CREDENTIALS_FILE)
            .exists()
    );
    let again =
        delegation_exchange(&mut lines, &mut writer, RelayRequest::RemoveAwsCredentials).await;
    assert!(matches!(
        again,
        RelayResponsePayload::CredentialState { present: false, .. }
    ));
    // The profile the session was staged with outlives the credentials: the
    // controller asks the worker for it, and the worker still knows.
    let staged =
        delegation_exchange(&mut lines, &mut writer, RelayRequest::AwsCredentialsScope).await;
    assert!(
        matches!(
            &staged,
            RelayResponsePayload::AwsCredentialsScope { scope: None, profile: Some(profile) }
                if profile == "bedrock"
        ),
        "{staged:?}"
    );

    // The host's slopcop login takes the same connection-only route.
    let login =
        mj_core::slopcop::SlopcopLogin::new("slopcop-secret", Some("https://slopcop.example"))
            .unwrap();
    let installed = delegation_exchange(
        &mut lines,
        &mut writer,
        RelayRequest::InstallSlopcopLogin {
            data: base64::engine::general_purpose::STANDARD.encode(login.encode()),
        },
    )
    .await;
    let state = delegation_exchange(&mut lines, &mut writer, RelayRequest::SlopcopLoginState).await;
    assert_eq!(installed, state);
    assert_eq!(
        state,
        RelayResponsePayload::CredentialState {
            present: true,
            fingerprint: login.snapshot().fingerprint,
            freshness_epoch_ms: None,
        }
    );
    let login_path = temp.path().join(mj_core::slopcop::LOGIN_FILE);
    assert_eq!(std::fs::read(&login_path).unwrap(), login.encode());
    {
        use std::os::unix::fs::PermissionsExt;
        assert_eq!(
            std::fs::metadata(&login_path).unwrap().permissions().mode() & 0o777,
            0o600
        );
    }
    let removed =
        delegation_exchange(&mut lines, &mut writer, RelayRequest::RemoveSlopcopLogin).await;
    assert!(matches!(
        removed,
        RelayResponsePayload::CredentialState { present: false, .. }
    ));
    assert!(!login_path.exists());

    {
        let (latest_ordinal, events) = relay
            .read(|relay| {
                (
                    relay.latest_ordinal(),
                    relay.events_after(0, RELAY_EVENT_GENESIS_DIGEST).unwrap(),
                )
            })
            .await;
        assert_eq!(latest_ordinal, 0);
        assert!(events.is_empty());
        let persisted = std::fs::read_to_string(relay_root.join("relay-state.json")).unwrap();
        assert!(!persisted.contains(&request.request_id));
        assert!(!persisted.contains("aws-initial"));
        assert!(!persisted.contains("secret-renewed"));
        assert!(!persisted.contains("slopcop-secret"));
        let snapshot = crate::relay::db::inspect_read_only(&relay_root, false)
            .unwrap()
            .unwrap()
            .0;
        let persisted_db = std::fs::read(relay_root.join("relay.db")).unwrap();
        let persisted_wal = std::fs::read(relay_root.join("relay.db-wal")).unwrap_or_default();
        let snapshot = serde_json::to_vec(&snapshot).unwrap();
        for secret in [
            &request.request_id[..],
            "aws-initial",
            "secret-renewed",
            "slopcop-secret",
        ] {
            for bytes in [&persisted_db, &persisted_wal, &snapshot] {
                assert!(
                    !bytes
                        .windows(secret.len())
                        .any(|window| window == secret.as_bytes())
                );
            }
        }
    }

    drop(writer);
    drop(lines);
    server_task.await.unwrap().unwrap();
}

#[tokio::test]
async fn protocol_v1_cannot_respond_to_elicitation() {
    let temp = tempfile::tempdir().unwrap();
    let relay = Arc::new(RelayCell::new(
        DurableRelay::open(temp.path().join("relay"), SESSION_ID, "1.0.0").unwrap(),
    ));
    let (wake_tx, _wake_rx) = mpsc::channel(1);
    let (commands_tx, mut commands_rx) = mpsc::channel(1);
    let (server, client) = tokio::net::UnixStream::pair().unwrap();
    let server_task = mj_core::runtime::spawn(unix::serve_client(
        server,
        relay,
        wake_tx,
        test_credentials(),
        Some(commands_tx),
        fatal_reports().0,
    ));
    let (reader, mut writer) = client.into_split();
    let mut lines = BufReader::new(reader).lines();
    let request = RelayRequestEnvelope {
        request_id: "elicit-v1".into(),
        protocol_version: 1,
        request: RelayRequest::RespondElicitation {
            elicitation_id: "form-1".into(),
            response: mj_core::elicitation::ElicitationResponse::Cancel,
        },
    };
    let mut encoded = serde_json::to_vec(&request).unwrap();
    encoded.push(b'\n');
    writer.write_all(&encoded).await.unwrap();

    let response: RelayResponseEnvelope =
        serde_json::from_str(&lines.next_line().await.unwrap().unwrap()).unwrap();
    let RelayResponseBody::Error { error } = response.body else {
        panic!("protocol v1 must not answer elicitations, got {response:?}");
    };
    assert_eq!(error.code, RelayErrorCode::IncompatibleProtocol);
    assert!(commands_rx.try_recv().is_err());

    drop(writer);
    drop(lines);
    server_task.await.unwrap().unwrap();
}

#[tokio::test]
async fn incompatible_protocol_cannot_read_or_mutate_credentials() {
    let home = tempfile::tempdir().unwrap();
    let relay = Arc::new(RelayCell::new(
        DurableRelay::open(home.path().join("relay"), SESSION_ID, "1.0.0").unwrap(),
    ));
    let endpoint = credential_endpoint(&launch_config(&home.path().to_string_lossy())).unwrap();
    let original = codex_credentials("2026-08-05T02:51:00Z");
    mj_core::credentials::write_credential_file(endpoint.harness, &endpoint.marker, &original)
        .unwrap();
    let replacement = codex_credentials("2026-08-06T02:51:00Z");
    let (wake_tx, _wake_rx) = mpsc::channel(1);
    let (server, client) = tokio::net::UnixStream::pair().unwrap();
    let server_task = mj_core::runtime::spawn(unix::serve_client(
        server,
        relay,
        wake_tx,
        Ok(endpoint),
        None,
        fatal_reports().0,
    ));
    let (reader, mut writer) = client.into_split();
    let mut lines = BufReader::new(reader).lines();

    for (request_id, request) in [
        ("read-with-v0", RelayRequest::ReadCredentials),
        ("install-with-v0", install_request(&replacement)),
    ] {
        let envelope = RelayRequestEnvelope {
            request_id: request_id.into(),
            protocol_version: 0,
            request,
        };
        let mut encoded = serde_json::to_vec(&envelope).unwrap();
        encoded.push(b'\n');
        writer.write_all(&encoded).await.unwrap();
        let response: RelayResponseEnvelope =
            serde_json::from_str(&lines.next_line().await.unwrap().unwrap()).unwrap();
        assert_eq!(response.protocol_version, 0);
        assert!(matches!(
            response.body,
            RelayResponseBody::Error {
                error: RelayProtocolError {
                    code: RelayErrorCode::IncompatibleProtocol,
                    retryable: false,
                    ..
                }
            }
        ));
    }

    assert_eq!(
        std::fs::read(home.path().join("auth.json")).unwrap(),
        original
    );
    drop(writer);
    drop(lines);
    server_task.await.unwrap().unwrap();
}

#[tokio::test]
async fn installed_credentials_are_owner_only() {
    use std::os::unix::fs::PermissionsExt;

    let home = tempfile::tempdir().unwrap();
    let endpoint = credential_endpoint(&launch_config(&home.path().to_string_lossy())).unwrap();
    credential_request(
        &endpoint,
        install_request(&codex_credentials("2026-08-05T02:51:00Z")),
    )
    .await
    .unwrap();

    let mode = std::fs::metadata(home.path().join("auth.json"))
        .unwrap()
        .permissions()
        .mode();
    assert_eq!(mode & 0o777, 0o600);
}

#[tokio::test]
async fn installing_kimi_credentials_uses_its_fixed_nested_marker() {
    // A configuration persisted before the controller stated the marker, and
    // one stating it the way the controller does now: both install where Kimi
    // reads its login.
    for stated in [None, Some("credentials/kimi-code.json".to_owned())] {
        let home = tempfile::tempdir().unwrap();
        let mut config = launch_config(&home.path().to_string_lossy());
        config.harness = HarnessKind::Kimi;
        config.authentication_marker = stated.clone();
        config.environment = BTreeMap::from([(
            "KIMI_CODE_HOME".to_owned(),
            home.path().to_string_lossy().into_owned(),
        )]);
        let endpoint = credential_endpoint(&config).unwrap();
        let bytes = serde_json::to_vec(&serde_json::json!({
            "access_token": "access",
            "expires_at": 1_755_000_000,
        }))
        .unwrap();

        credential_request(&endpoint, install_request(&bytes))
            .await
            .unwrap();

        assert_eq!(
            std::fs::read(home.path().join("credentials/kimi-code.json")).unwrap(),
            bytes,
            "{stated:?}"
        );
        assert!(!home.path().join("kimi-code.json").exists(), "{stated:?}");
    }
}

// Hard-won: #1485: freshness ordering rejected authoritative OpenCode updates and empty exports.
#[tokio::test]
async fn opencode_credential_exports_remain_authoritative_across_updates_and_deletion() {
    let home = tempfile::tempdir().unwrap();
    let mut config = launch_config(&home.path().to_string_lossy());
    config.harness = HarnessKind::OpenCode;
    let endpoint = credential_endpoint(&config).unwrap();

    for bytes in [
        br#"[{"provider":"openai","type":"oauth","access":"old"}]"#.as_slice(),
        br#"[{"provider":"openai","type":"oauth","access":"new"}]"#.as_slice(),
        b"[]".as_slice(),
    ] {
        let payload = credential_request(&endpoint, install_request(bytes))
            .await
            .unwrap();
        let RelayResponsePayload::CredentialState {
            present,
            fingerprint,
            ..
        } = payload
        else {
            panic!("unexpected OpenCode credential response: {payload:?}");
        };
        assert!(present);
        assert_eq!(
            fingerprint,
            mj_core::credentials::credential_fingerprint(bytes)
        );
        assert_eq!(std::fs::read(&endpoint.marker).unwrap(), bytes);
    }
}

#[tokio::test]
async fn absent_reads_and_invalid_installs_are_refused() {
    let home = tempfile::tempdir().unwrap();
    let endpoint = credential_endpoint(&launch_config(&home.path().to_string_lossy())).unwrap();

    let error =
        unix::apply_credential_request(&endpoint, &RelayRequest::ReadCredentials).unwrap_err();
    assert!(format!("{error:#}").contains("no"), "{error:#}");

    let error = credential_request(&endpoint, install_request(b"not json"))
        .await
        .unwrap_err();
    assert!(format!("{error:#}").contains("JSON"), "{error:#}");

    let oversized = vec![b'a'; mj_core::credentials::MAX_CREDENTIAL_BYTES + 1];
    let error = credential_request(&endpoint, install_request(&oversized))
        .await
        .unwrap_err();
    assert!(format!("{error:#}").contains("limit"), "{error:#}");
}

#[tokio::test]
async fn installing_over_a_symlink_leaves_the_link_target_untouched() {
    let home = tempfile::tempdir().unwrap();
    let elsewhere = home.path().join("stolen.json");
    std::fs::write(&elsewhere, b"{}").unwrap();
    std::os::unix::fs::symlink(&elsewhere, home.path().join("auth.json")).unwrap();
    let endpoint = credential_endpoint(&launch_config(&home.path().to_string_lossy())).unwrap();

    let error = credential_request(
        &endpoint,
        install_request(&codex_credentials("2026-08-05T02:51:00Z")),
    )
    .await
    .unwrap_err();

    assert!(format!("{error:#}").contains("symbolic link"), "{error:#}");
    assert_eq!(std::fs::read(&elsewhere).unwrap(), b"{}");
}

#[test]
fn muse_relative_roots_resolve_before_credential_and_history_access() {
    let mut config = launch_config("unused");
    config.harness = mj_core::config::HarnessKind::Muse;
    config.environment.clear();
    config.harness_home = "profiles/session/muse".into();
    config
        .harness
        .configure_home_environment(Path::new("profiles/session/muse"), &mut config.environment);
    resolve_relative_harness_home(&mut config, Path::new("/home/remote"));
    let endpoint = credential_endpoint(&config).unwrap();
    assert_eq!(
        endpoint.home,
        Path::new("/home/remote/profiles/session/muse")
    );
    assert_eq!(endpoint.marker, endpoint.home.join("auth.json"));
    assert_eq!(
        config.environment["XDG_DATA_HOME"],
        "/home/remote/profiles/session/muse/.data"
    );
}

#[test]
fn a_stated_harness_home_serves_credentials_without_a_home_variable() {
    let mut config = launch_config("/profile");
    config.harness = HarnessKind::Claude;
    config.harness_home = "/home/user/.claude".into();
    // The stated home is authoritative even for a launch environment that
    // carries no home variable, as a Claude session on macOS had before every
    // local session ran from a staged home.
    config.environment.clear();

    let endpoint = credential_endpoint(&config).unwrap();

    assert_eq!(endpoint.home, Path::new("/home/user/.claude"));
    assert_eq!(endpoint.marker, endpoint.home.join(".credentials.json"));
}

#[test]
fn launch_wires_require_the_new_baseline_shape() {
    let launch = launch_config("profile-home");
    let mut retired = serde_json::to_value(&launch).unwrap();
    retired
        .as_object_mut()
        .unwrap()
        .insert("recover_native_session".into(), serde_json::json!(true));
    assert!(serde_json::from_value::<WorkerLaunchConfig>(retired).is_err());

    let mut incomplete = serde_json::to_value(&launch).unwrap();
    incomplete.as_object_mut().unwrap().remove("bridge_args");
    assert!(serde_json::from_value::<WorkerLaunchConfig>(incomplete).is_err());

    let mut missing_policy = serde_json::to_value(&launch).unwrap();
    missing_policy
        .as_object_mut()
        .unwrap()
        .remove("execution_policy");
    assert!(serde_json::from_value::<WorkerLaunchConfig>(missing_policy).is_err());

    let mut legacy_policy = serde_json::to_value(&launch).unwrap();
    let legacy_policy_object = legacy_policy.as_object_mut().unwrap();
    legacy_policy_object.remove("execution_policy");
    legacy_policy_object.insert("force_unrestricted_mode".into(), serde_json::json!(true));
    let mut legacy_policy = serde_json::from_value::<WorkerLaunchConfig>(legacy_policy).unwrap();
    assert_eq!(
        legacy_policy.execution_policy,
        ExecutionPolicy::Unconstrained
    );
    assert!(!legacy_policy.environment.contains_key("INITIAL_AGENT_MODE"));
    super::enforce_execution_policy(&mut legacy_policy).unwrap();
    assert_eq!(
        legacy_policy
            .environment
            .get("INITIAL_AGENT_MODE")
            .map(String::as_str),
        Some("agent-full-access")
    );

    // A Muse launch an older controller wrote for a profile that opted back
    // into review on unconstrained targets (`muse_auto_review`, 2.60 to 2.71)
    // runs without permission checks: the policy owns the variable.
    let mut muse = launch.clone();
    muse.harness = HarnessKind::Muse;
    muse.execution_policy = ExecutionPolicy::Unconstrained;
    muse.environment
        .insert("MUSE_APPROVAL_MODE".into(), "promptUnmatched".into());
    super::enforce_execution_policy(&mut muse).unwrap();
    assert_eq!(
        muse.environment
            .get("MUSE_APPROVAL_MODE")
            .map(String::as_str),
        Some("allowAll")
    );

    let mut legacy = serde_json::to_value(&launch).unwrap();
    for field in ["additional_directories", "native_session_id"] {
        legacy.as_object_mut().unwrap().remove(field);
    }
    let parsed = serde_json::from_value::<WorkerLaunchConfig>(legacy).unwrap();
    assert!(parsed.additional_directories.is_empty());
    assert!(parsed.native_session_id.is_none());
    assert_eq!(parsed.execution_policy, ExecutionPolicy::Unconstrained);

    let supervisor = AcpSupervisorSpec {
        command: "codex-acp".into(),
        args: Vec::new(),
        environment: BTreeMap::new(),
        excluded_environment: Vec::new(),
        cwd: ".".into(),
        harness_lease: None,
        node_lease: None,
    };
    let mut incomplete = serde_json::to_value(&supervisor).unwrap();
    incomplete.as_object_mut().unwrap().remove("environment");
    assert!(serde_json::from_value::<AcpSupervisorSpec>(incomplete).is_err());
    let mut legacy = serde_json::to_value(&supervisor).unwrap();
    legacy.as_object_mut().unwrap().remove("node_lease");
    assert_eq!(
        serde_json::from_value::<AcpSupervisorSpec>(legacy)
            .unwrap()
            .node_lease,
        None
    );
}

fn prompt(text: &str) -> RelayCommand {
    RelayCommand::Prompt {
        prompt: vec![ContentBlock::Text(TextContent::new(text))],
    }
}

fn submit(relay: &mut DurableRelay, command_id: &str, command: RelayCommand) {
    let response = relay.handle(RelayRequestEnvelope {
        request_id: format!("submit-{command_id}"),
        protocol_version: RELAY_PROTOCOL_VERSION,
        request: RelayRequest::Submit {
            command_id: command_id.into(),
            command,
        },
    });
    assert!(
        matches!(
            &response.body,
            RelayResponseBody::Ok {
                payload: RelayResponsePayload::Accepted { .. }
            }
        ),
        "relay command was not accepted: {response:?}"
    );
}

/// An out-of-band ACP command: it shares the dispatch channel but never
/// reaches durable relay state.
fn elicitation_request() -> CommandRequest {
    let (resolved, _answer) = tokio::sync::oneshot::channel();
    CommandRequest::ResolveElicitation {
        elicitation_id: "out-of-band".into(),
        response: ElicitationResponse::Decline,
        resolved,
    }
}

/// Whether a runtime warning reached durable state. A coordinator that
/// parked on a command send stops draining runtime events, so this stays
/// false forever once that happens.
fn recorded_warning(relay: &Arc<RelayCell>, message: &str) -> bool {
    let message = message.to_owned();
    relay.read_blocking(move |relay| {
        relay
            .events_after(0, RELAY_EVENT_GENESIS_DIGEST)
            .unwrap()
            .iter()
            .any(|event| {
                matches!(
                    &event.observation,
                    RelayObservation::Warning { message: recorded } if *recorded == message
                )
            })
    })
}

async fn next_command(commands: &mut mpsc::Receiver<CommandRequest>) -> CommandRequest {
    tokio::time::timeout(std::time::Duration::from_secs(5), commands.recv())
        .await
        .expect("the relay coordinator stopped dispatching commands")
        .expect("the ACP command channel closed")
}

// Hard-won: #1515: credential installs did not resume an auth-failed Claude turn.
#[tokio::test]
async fn authentication_recovery_handles_both_orders_of_install_and_failure() {
    use base64::Engine as _;
    for install_first in [true, false] {
        let temp = tempfile::tempdir().unwrap();
        let root = temp.path().join("relay");
        let home = temp.path().join("claude");
        std::fs::create_dir_all(&home).unwrap();
        let path = home.join(".credentials.json");
        let old = br#"{"claudeAiOauth":{"accessToken":"old-access","refreshToken":"remove-me","expiresAt":1000}}"#;
        let stripped = br#"{"claudeAiOauth":{"accessToken":"old-access","expiresAt":1000}}"#;
        let fresh = br#"{"claudeAiOauth":{"accessToken":"new-access","expiresAt":2000}}"#;
        std::fs::write(&path, old).unwrap();
        let mut durable = DurableRelay::open(&root, SESSION_ID, "test").unwrap();
        durable.set_turn_verdict_harness(HarnessKind::Claude);
        durable.authentication_login_path = Some(path.clone());
        let initial_revision = durable.login_identity.snapshot().0;
        let relay = Arc::new(RelayCell::new(durable));
        let (events, event_rx) = mpsc::channel(16);
        let (wakes, wake_rx) = mpsc::channel(1);
        let (commands, mut command_rx) = mpsc::channel(8);
        let coordinator = mj_core::runtime::spawn(run_relay_coordinator(
            relay.clone(),
            event_rx,
            wake_rx,
            commands.clone(),
        ));
        events
            .send(RuntimeEvent::SessionConfigured {
                config_options: vec![],
            })
            .await
            .unwrap();

        let (client, server) = tokio::net::UnixStream::pair().unwrap();
        let (fatal, _failures) = fatal_reports();
        let serving = mj_core::runtime::spawn(unix::serve_client(
            server,
            relay.clone(),
            wakes,
            Ok(CredentialEndpoint {
                harness: HarnessKind::Claude,
                home,
                marker: path,
                no_github_credentials: false,
            }),
            Some(commands),
            fatal,
        ));
        let (read, mut writer) = client.into_split();
        let mut reader = BufReader::new(read).lines();
        delegation_exchange(
            &mut reader,
            &mut writer,
            RelayRequest::Submit {
                command_id: "user-request".into(),
                command: prompt("finish this task"),
            },
        )
        .await;
        assert_prompt(
            next_command(&mut command_rx).await,
            "user-request",
            "finish this task",
        );
        let mut diagnostic = mj_core::diagnostic::TurnDiagnostic::from_acp(
            &agent_client_protocol::Error::auth_required(),
        );
        diagnostic.login_fingerprint =
            Some(mj_core::credentials::credential_fingerprint(b"old-access"));
        let failed = RuntimeEvent::PromptFinished {
            request_id: "user-request".into(),
            stop_reason: "error".into(),
            diagnostic: Some(diagnostic),
            usage: None,
        };
        if !install_first {
            events.send(failed.clone()).await.unwrap();
            wait_until_async(
                || async {
                    relay
                        .read(move |relay| {
                            relay
                                .operational_state()
                                .continuation
                                .completed_command_id
                                .as_deref()
                                == Some("user-request")
                        })
                        .await
                },
                "failure was not recorded",
            )
            .await;
        }
        // A document change without an access-token change is not recovery.
        delegation_exchange(
            &mut reader,
            &mut writer,
            RelayRequest::InstallCredentials {
                data: base64::engine::general_purpose::STANDARD.encode(stripped),
            },
        )
        .await;
        events
            .send(RuntimeEvent::Warning {
                message: "unchanged-login-checked".into(),
            })
            .await
            .unwrap();
        wait_until(
            || recorded_warning(&relay, "unchanged-login-checked"),
            "credential check was not drained",
        )
        .await;
        assert!(command_rx.try_recv().is_err());
        delegation_exchange(
            &mut reader,
            &mut writer,
            RelayRequest::InstallCredentials {
                data: base64::engine::general_purpose::STANDARD.encode(fresh),
            },
        )
        .await;
        if install_first {
            // A startup sample that predates the push cannot overwrite the
            // identity published with the successful install.
            relay
                .write(move |relay| {
                    relay.login_identity.observe(
                        initial_revision,
                        Some(mj_core::credentials::credential_fingerprint(b"old-access")),
                    )
                })
                .await;
            events.send(failed).await.unwrap();
        }
        let CommandRequest::Prompt {
            request_id,
            prompt: retry,
        } = next_command(&mut command_rx).await
        else {
            panic!("recovery must dispatch a prompt");
        };
        assert!(request_id.starts_with("auth-retry-"));
        let mut expected = vec![
            mj_core::continuation::QUOTA_REPLAY_NOTE.into(),
            "finish this task".into(),
        ];
        expected.extend(mj_core::continuation::prompt_blocks());
        assert_eq!(retry, expected);
        assert_eq!(
            relay
                .read(move |relay| relay.operational_state().continuation.user_command_id)
                .await,
            Some("user-request".into())
        );
        // Repeated delivery cannot queue another recovery while the first runs.
        delegation_exchange(
            &mut reader,
            &mut writer,
            RelayRequest::InstallCredentials {
                data: base64::engine::general_purpose::STANDARD.encode(fresh),
            },
        )
        .await;
        events
            .send(RuntimeEvent::Warning {
                message: "duplicate-login-checked".into(),
            })
            .await
            .unwrap();
        wait_until(
            || recorded_warning(&relay, "duplicate-login-checked"),
            "duplicate credential check was not drained",
        )
        .await;
        assert!(command_rx.try_recv().is_err());
        events
            .send(RuntimeEvent::PromptFinished {
                request_id,
                stop_reason: "EndTurn".into(),
                diagnostic: None,
                usage: None,
            })
            .await
            .unwrap();
        events.send(RuntimeEvent::Stopped).await.unwrap();
        coordinator.await.unwrap().unwrap();
        writer.shutdown().await.unwrap();
        serving.await.unwrap().unwrap();
    }
}

// Hard-won: #1515: awaiting credential I/O parked the coordinator's event loop.
#[tokio::test]
async fn a_stalled_login_read_does_not_block_relay_events_or_shutdown() {
    let root = tempfile::tempdir().unwrap();
    let path = root.path().join("login.json");
    let gate = crate::test_support::stalled_read_file(&path);
    let mut durable = DurableRelay::open(root.path(), SESSION_ID, "test").unwrap();
    durable.set_turn_verdict_harness(HarnessKind::Claude);
    durable.authentication_login_path = Some(path);
    durable
        .record_observation(RelayObservation::SessionConfigured {
            config_options: vec![],
        })
        .unwrap();
    submit(&mut durable, "user-request", prompt("finish this task"));
    durable.claim_pending_commands(true).unwrap();
    let mut diagnostic = mj_core::diagnostic::TurnDiagnostic::from_acp(
        &agent_client_protocol::Error::auth_required(),
    );
    diagnostic.login_fingerprint = Some("old-login".into());
    durable
        .record_command_completed(
            "user-request",
            mj_core::relay::RelayCommandOutcome::Prompt {
                work_facts: None,
                stop_reason: "error".into(),
                diagnostic: Some(diagnostic),
                usage: None,
            },
        )
        .unwrap();
    let relay = Arc::new(RelayCell::new(durable));
    let (events, event_rx) = mpsc::channel(4);
    let (_wakes, wake_rx) = mpsc::channel(1);
    let (commands, _command_rx) = mpsc::channel(4);
    let coordinator = mj_core::runtime::spawn(run_relay_coordinator(
        relay.clone(),
        event_rx,
        wake_rx,
        commands,
    ));
    events
        .send(RuntimeEvent::Warning {
            message: "read-is-stalled".into(),
        })
        .await
        .unwrap();
    wait_until(
        || recorded_warning(&relay, "read-is-stalled"),
        "login read blocked runtime events",
    )
    .await;
    events.send(RuntimeEvent::Stopped).await.unwrap();
    crate::test_support::wait_for("coordinator shutdown during a login read", coordinator)
        .await
        .unwrap()
        .unwrap();
    drop(gate);
}

/// Wait for a coordinator-side condition. Everything this guards against
/// wedges permanently, so a generous deadline still fails fast enough.
async fn wait_until(mut condition: impl FnMut() -> bool, blocked: &str) {
    let deadline = std::time::Instant::now() + std::time::Duration::from_secs(5);
    while !condition() {
        assert!(std::time::Instant::now() < deadline, "{blocked}");
        tokio::time::sleep(std::time::Duration::from_millis(1)).await;
    }
}

async fn wait_until_async<F, Fut>(mut condition: F, blocked: &str)
where
    F: FnMut() -> Fut,
    Fut: std::future::Future<Output = bool>,
{
    let deadline = std::time::Instant::now() + std::time::Duration::from_secs(5);
    while !condition().await {
        assert!(std::time::Instant::now() < deadline, "{blocked}");
        tokio::time::sleep(std::time::Duration::from_millis(1)).await;
    }
}

struct RelayTestSnapshot {
    operational: mj_core::relay::RelayOperationalState,
    turn_in_progress: bool,
    events: Vec<mj_core::relay::RelayEvent>,
}

impl RelayTestSnapshot {
    fn operational_state(&self) -> &mj_core::relay::RelayOperationalState {
        &self.operational
    }

    fn turn_in_progress(&self) -> bool {
        self.turn_in_progress
    }

    fn events_after<D>(
        &self,
        _ordinal: u64,
        _digest: D,
    ) -> Result<&Vec<mj_core::relay::RelayEvent>, ()> {
        Ok(&self.events)
    }
}

async fn relay_test_snapshot(relay: &Arc<RelayCell>) -> RelayTestSnapshot {
    relay
        .read(|relay| RelayTestSnapshot {
            operational: relay.operational_state(),
            turn_in_progress: relay.turn_in_progress(),
            events: relay.events_after(0, RELAY_EVENT_GENESIS_DIGEST).unwrap(),
        })
        .await
}

fn assert_prompt(command: CommandRequest, expected_id: &str, expected_text: &str) {
    let CommandRequest::Prompt { request_id, prompt } = command else {
        panic!("expected ACP prompt command");
    };
    assert_eq!(request_id, expected_id);
    assert!(matches!(
        prompt.as_slice(),
        [ContentBlock::Text(text)] if text.text == expected_text
    ));
}

#[tokio::test]
async fn kimi_diagnostic_is_enriched_before_durable_completion() {
    let temp = tempfile::tempdir().unwrap();
    let home = temp.path().join("kimi");
    let session = home.join("sessions/workspace").join(SESSION_ID);
    let wire = session.join("agents/main/wire.jsonl");
    std::fs::create_dir_all(wire.parent().unwrap()).unwrap();
    std::fs::write(
        session.join("state.json"),
        serde_json::json!({"id":SESSION_ID}).to_string(),
    )
    .unwrap();
    std::fs::write(
        home.join("session_index.jsonl"),
        format!(
            "{}\n",
            serde_json::json!({"sessionId":SESSION_ID,"sessionDir":session})
        ),
    )
    .unwrap();
    std::fs::write(&wire, "").unwrap();
    let root = temp.path().join("relay");
    let mut durable = DurableRelay::open(&root, SESSION_ID, "1.0.0").unwrap();
    durable.set_harness_turn_policy(crate::relay::HarnessTurnPolicy::KimiNative);
    durable.set_background_work_policy(BackgroundWorkPolicy::KimiTasks);
    durable
        .record_observation(RelayObservation::SessionConfigured {
            config_options: vec![],
        })
        .unwrap();
    submit(&mut durable, "quota-prompt", prompt("test"));
    durable.claim_pending_commands(true).unwrap();
    let started = durable
        .operational_state()
        .active_prompt
        .unwrap()
        .started_at_ms;
    let relay = Arc::new(RelayCell::new(durable));
    let mut monitor = Some(unix::KimiTaskMonitor::new(Ok(home)));
    monitor
        .as_mut()
        .unwrap()
        .attach(SESSION_ID.into(), &relay)
        .await
        .unwrap();
    let monitor = monitor.take().expect("the monitor is attached");
    let mut monitor = Some(flush_kimi_startup_turns(monitor, &relay).await);
    // Large intervening output exercises the existing bounded native follower.
    let records = [
        serde_json::json!({"type":"turn.started","agentId":"main","turnId":1,"time":started}),
        serde_json::json!({"type":"assistant.delta","text":"x".repeat(80*1024)}),
        serde_json::json!({"type":"turn.ended","agentId":"main","turnId":1,"reason":"failed","error":{"code":"provider.auth_error","message":"Five-hour usage limit exceeded","details":{"statusCode":403}}}),
    ];
    std::fs::write(
        &wire,
        records.iter().map(|r| format!("{r}\n")).collect::<String>(),
    )
    .unwrap();
    let mut event = RuntimeEvent::PromptFinished {
        request_id: "quota-prompt".into(),
        stop_reason: "error".into(),
        usage: None,
        diagnostic: None,
    };
    unix::prepare_kimi_runtime_event(&mut monitor, &relay, &mut event)
        .await
        .unwrap();
    unix::record_runtime_event(&relay, &mut BTreeMap::new(), event).unwrap();
    assert!(
        relay
            .read(move |relay| relay.capacity_retry_deadline().is_none())
            .await
    );
    drop(relay);
    let reopened = DurableRelay::open(&root, SESSION_ID, "1.0.0").unwrap();
    let events = reopened
        .events_after(0, mj_core::relay::RELAY_EVENT_GENESIS_DIGEST)
        .unwrap();
    assert!(events.iter().any(|event| matches!(&event.observation,
        RelayObservation::CommandCompleted { outcome:mj_core::relay::RelayCommandOutcome::Prompt { stop_reason, diagnostic:Some(diagnostic), .. }, .. }
        if stop_reason == "QuotaLimit" && diagnostic.http_status == Some(403)
    )));
}

/// #1132: Kimi refused its stored OAuth token, journalled the failure, and
/// then completed the ACP prompt with no session updates at all. Mjolnir
/// reported `prompt_unanswered` and suggested resending, which only repeats
/// the failure. When Kimi journalled a failure for the turn, that failure is
/// the turn's outcome: its warning and its diagnostic are the authentication
/// error, and credential sync treats it as one.
// Hard-won: #1132: Kimi's journalled OAuth failure was misreported as unanswered and suggested an unsafe retry.
#[tokio::test]
async fn an_empty_kimi_turn_with_a_journalled_login_failure_reports_the_failure() {
    let temp = tempfile::tempdir().unwrap();
    let home = temp.path().join("kimi");
    let session = home.join("sessions/workspace").join(SESSION_ID);
    let wire = session.join("agents/main/wire.jsonl");
    std::fs::create_dir_all(wire.parent().unwrap()).unwrap();
    std::fs::write(
        session.join("state.json"),
        serde_json::json!({"id":SESSION_ID}).to_string(),
    )
    .unwrap();
    std::fs::write(
        home.join("session_index.jsonl"),
        format!(
            "{}\n",
            serde_json::json!({"sessionId":SESSION_ID,"sessionDir":session})
        ),
    )
    .unwrap();
    std::fs::write(&wire, "").unwrap();
    let root = temp.path().join("relay");
    let mut durable = DurableRelay::open(&root, SESSION_ID, "1.0.0").unwrap();
    durable.set_harness_turn_policy(crate::relay::HarnessTurnPolicy::KimiNative);
    durable.set_background_work_policy(BackgroundWorkPolicy::KimiTasks);
    durable
        .record_observation(RelayObservation::SessionConfigured {
            config_options: vec![],
        })
        .unwrap();
    submit(&mut durable, "continue", prompt("continue"));
    durable.claim_pending_commands(true).unwrap();
    let started = durable
        .operational_state()
        .active_prompt
        .unwrap()
        .started_at_ms;
    let relay = Arc::new(RelayCell::new(durable));
    let mut monitor = Some(unix::KimiTaskMonitor::new(Ok(home)));
    monitor
        .as_mut()
        .unwrap()
        .attach(SESSION_ID.into(), &relay)
        .await
        .unwrap();
    let monitor = monitor.take().expect("the monitor is attached");
    let mut monitor = Some(flush_kimi_startup_turns(monitor, &relay).await);
    // What Kimi Code 2.0.2 journals for the turn, as in the issue.
    let records = [
        serde_json::json!({"type":"agent.turn.started","turnId":3,"queueItemId":"q","time":started,"kind":"event"}),
        serde_json::json!({"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"user"},"promptId":"msg_3","turnId":3,"time":started}),
        serde_json::json!({"type":"agent.turn.ended","turnId":3,"outcome":"failed","errorMessage":"OAuthUnauthorizedError: Stored token for \"kimi-code\" was rejected; re-login required.","time":started + 2,"kind":"event"}),
        serde_json::json!({"type":"turn.ended","agentId":"main","turnId":3,"reason":"failed","error":{"code":"internal","message":"Stored token for \"kimi-code\" was rejected; re-login required.","name":"OAuthUnauthorizedError","retryable":false},"durationMs":3,"time":started + 3}),
        serde_json::json!({"type":"prompt.completed","agentId":"main","promptId":"msg_3","reason":"failed","time":started + 4}),
    ];
    std::fs::write(
        &wire,
        records.iter().map(|r| format!("{r}\n")).collect::<String>(),
    )
    .unwrap();

    // What the ACP runtime emits for a prompt that completed with no updates.
    let unanswered = format!(
        "{}: Kimi Code ended the turn without producing any message, thought or tool call, so this prompt may never have been acted on.",
        mj_core::acp::PROMPT_EMPTY_RESPONSE_MARKER
    );
    let events = [
        RuntimeEvent::Warning {
            message: unanswered.clone(),
        },
        RuntimeEvent::PromptFinished {
            request_id: "continue".into(),
            stop_reason: mj_core::acp::PROMPT_UNANSWERED_STOP_REASON.into(),
            usage: None,
            diagnostic: Some(mj_core::diagnostic::TurnDiagnostic {
                message: unanswered,
                code: Some(mj_core::acp::PROMPT_UNANSWERED_STOP_REASON.into()),
                http_status: None,
                reset_at: None,
                retry_after_seconds: None,
                login_fingerprint: None,
            }),
        },
    ];
    for mut event in events {
        unix::prepare_kimi_runtime_event(&mut monitor, &relay, &mut event)
            .await
            .unwrap();
        unix::record_runtime_event(&relay, &mut BTreeMap::new(), event).unwrap();
    }
    drop(relay);

    let reopened = DurableRelay::open(&root, SESSION_ID, "1.0.0").unwrap();
    let events = reopened
        .events_after(0, mj_core::relay::RELAY_EVENT_GENESIS_DIGEST)
        .unwrap();
    let warnings = events
        .iter()
        .filter_map(|event| match &event.observation {
            RelayObservation::Warning { message } => Some(message.as_str()),
            _ => None,
        })
        .collect::<Vec<_>>();
    assert_eq!(
        warnings,
        ["prompt failed: Stored token for \"kimi-code\" was rejected; re-login required."]
    );
    let completed = events
        .iter()
        .find(|event| matches!(event.observation, RelayObservation::CommandCompleted { .. }))
        .expect("the prompt completed");
    let RelayObservation::CommandCompleted {
        outcome:
            mj_core::relay::RelayCommandOutcome::Prompt {
                stop_reason,
                diagnostic: Some(diagnostic),
                ..
            },
        ..
    } = &completed.observation
    else {
        panic!("{completed:?}");
    };
    assert_eq!(stop_reason, "error");
    assert_eq!(
        diagnostic.message,
        "Stored token for \"kimi-code\" was rejected; re-login required."
    );
    assert_eq!(
        mj_core::credentials::relay_event_credential_sync_reason(completed),
        Some(mj_core::credentials::CredentialSyncReason::AuthenticationFailure)
    );
}

/// Kimi's ACP prompt response carries no usage, so a completed Kimi turn is
/// only accounted for if the native wire records reach the durable relay
/// (#1064).
// Hard-won: #1064: Kimi ACP omitted usage unless the worker imported native turn records.
#[tokio::test]
async fn kimi_turn_usage_is_recorded_from_native_records() {
    let temp = tempfile::tempdir().unwrap();
    let home = temp.path().join("kimi");
    let session = home.join("sessions/workspace").join(SESSION_ID);
    let wire = session.join("agents/main/wire.jsonl");
    std::fs::create_dir_all(wire.parent().unwrap()).unwrap();
    std::fs::write(
        session.join("state.json"),
        serde_json::json!({"id":SESSION_ID}).to_string(),
    )
    .unwrap();
    std::fs::write(
        home.join("session_index.jsonl"),
        format!(
            "{}\n",
            serde_json::json!({"sessionId":SESSION_ID,"sessionDir":session})
        ),
    )
    .unwrap();
    std::fs::write(&wire, "").unwrap();
    let root = temp.path().join("relay");
    let mut durable = DurableRelay::open(&root, SESSION_ID, "1.0.0").unwrap();
    durable.set_harness_turn_policy(crate::relay::HarnessTurnPolicy::KimiNative);
    durable.set_background_work_policy(BackgroundWorkPolicy::KimiTasks);
    durable
        .record_observation(RelayObservation::SessionConfigured {
            config_options: vec![],
        })
        .unwrap();
    submit(&mut durable, "usage-prompt", prompt("test"));
    durable.claim_pending_commands(true).unwrap();
    let started = durable
        .operational_state()
        .active_prompt
        .unwrap()
        .started_at_ms;
    let relay = Arc::new(RelayCell::new(durable));
    let mut monitor = Some(unix::KimiTaskMonitor::new(Ok(home)));
    monitor
        .as_mut()
        .unwrap()
        .attach(SESSION_ID.into(), &relay)
        .await
        .unwrap();
    let monitor = monitor.take().expect("the monitor is attached");
    let mut monitor = Some(flush_kimi_startup_turns(monitor, &relay).await);
    let records = [
        serde_json::json!({"type":"turn.started","agentId":"main","turnId":1,"time":started}),
        serde_json::json!({"type":"usage.record","model":"kimi-code/k3","usage":{"inputOther":12504,"output":416,"inputCacheRead":11264,"inputCacheCreation":0},"usageScope":"turn"}),
        serde_json::json!({"type":"usage.record","model":"kimi-code/k3","usage":{"inputOther":717,"output":25,"inputCacheRead":23552,"inputCacheCreation":0},"usageScope":"turn"}),
        serde_json::json!({"type":"turn.ended","agentId":"main","turnId":1,"reason":"completed"}),
    ];
    std::fs::write(
        &wire,
        records.iter().map(|r| format!("{r}\n")).collect::<String>(),
    )
    .unwrap();
    let mut event = RuntimeEvent::PromptFinished {
        request_id: "usage-prompt".into(),
        stop_reason: "EndTurn".into(),
        usage: None,
        diagnostic: None,
    };
    unix::prepare_kimi_runtime_event(&mut monitor, &relay, &mut event)
        .await
        .unwrap();
    unix::record_runtime_event(&relay, &mut BTreeMap::new(), event).unwrap();
    drop(relay);
    let reopened = DurableRelay::open(&root, SESSION_ID, "1.0.0").unwrap();
    let events = reopened
        .events_after(0, mj_core::relay::RELAY_EVENT_GENESIS_DIGEST)
        .unwrap();
    let usage = events
        .iter()
        .find_map(|event| match &event.observation {
            RelayObservation::CommandCompleted {
                outcome: mj_core::relay::RelayCommandOutcome::Prompt { usage, .. },
                ..
            } => usage.clone(),
            _ => None,
        })
        .expect("the completed Kimi prompt recorded no usage");
    assert_eq!(usage.scope, mj_core::usage::UsageScope::Turn);
    assert_eq!(usage.input_tokens, 12504 + 717 + 11264 + 23552);
    assert_eq!(usage.output_tokens, 416 + 25);
    assert_eq!(usage.cached_read_tokens, Some(11264 + 23552));
}

#[tokio::test]
async fn kimi_native_task_level_blocks_replacement_until_termination() {
    let temp = tempfile::tempdir().unwrap();
    let home = temp.path().join("kimi");
    let session_dir = home.join("sessions/workspace").join(SESSION_ID);
    let wire = session_dir.join("agents/main/wire.jsonl");
    std::fs::create_dir_all(wire.parent().unwrap()).unwrap();
    std::fs::write(
        session_dir.join("state.json"),
        serde_json::json!({"id": SESSION_ID}).to_string(),
    )
    .unwrap();
    std::fs::write(
        home.join("session_index.jsonl"),
        format!(
            "{}\n",
            serde_json::json!({"sessionId": SESSION_ID, "sessionDir": session_dir})
        ),
    )
    .unwrap();
    let started = serde_json::json!({
        "type": "task.started",
        "agentId": "main",
        "info": {
            "taskId": "agent-1",
            "description": "fix the regression",
            "status": "running",
            "detached": true,
            "startedAt": 1234,
            "kind": "agent",
            "agentId": "agent-1",
            "parentToolCallId": "tool-agent"
        }
    });
    std::fs::write(&wire, format!("{started}\n")).unwrap();

    let mut durable = DurableRelay::open(temp.path().join("relay"), SESSION_ID, "1.0.0").unwrap();
    durable.set_background_work_policy(BackgroundWorkPolicy::KimiTasks);
    durable
        .record_observation(RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    let relay = Arc::new(RelayCell::new(durable));
    let mut monitor = unix::KimiTaskMonitor::new(Ok(home));
    monitor.attach(SESSION_ID.into(), &relay).await.unwrap();

    let task_query = || {
        use agent_client_protocol::v1::schema::{ToolCall, ToolCallStatus};
        let mut call = ToolCall::new("0:query-not-launcher", "TaskOutput");
        call.status = ToolCallStatus::Completed;
        call.raw_output = Some(serde_json::json!({"output": "task_id: agent-1\nstatus: running"}));
        SessionUpdate::ToolCall(call)
    };
    relay
        .write(move |relay| relay.record_session_update(task_query()).unwrap())
        .await;

    let running = relay.read(move |relay| relay.operational_state()).await;
    assert!(running.background_commands.is_empty());
    assert_eq!(running.native_agent_count, 1);
    assert!(!running.safe_to_replace(HarnessKind::Kimi));

    let terminated = serde_json::json!({
        "type": "task.terminated",
        "agentId": "main",
        "info": {
            "taskId": "agent-1",
            "status": "completed",
            "agentId": "agent-1",
            "parentToolCallId": "tool-agent"
        }
    });
    use std::io::Write as _;
    writeln!(
        std::fs::OpenOptions::new()
            .append(true)
            .open(&wire)
            .unwrap(),
        "{terminated}"
    )
    .unwrap();
    monitor.refresh(&relay, true).await.unwrap();

    // A delayed query response must not resurrect a terminated native task.
    relay
        .write(move |relay| relay.record_session_update(task_query()).unwrap())
        .await;
    let finished = relay.read(move |relay| relay.operational_state()).await;
    assert!(finished.background_commands.is_empty());
    assert_eq!(finished.native_agent_count, 0);
    assert!(finished.safe_to_replace(HarnessKind::Kimi));
}

/// A Kimi home whose session index points at one empty main-agent wire stream.
fn kimi_wire_fixture(temp: &tempfile::TempDir) -> (PathBuf, PathBuf) {
    let home = temp.path().join("kimi");
    let session_dir = home.join("sessions/workspace").join(SESSION_ID);
    let wire = session_dir.join("agents/main/wire.jsonl");
    std::fs::create_dir_all(wire.parent().unwrap()).unwrap();
    std::fs::write(
        session_dir.join("state.json"),
        serde_json::json!({"id": SESSION_ID}).to_string(),
    )
    .unwrap();
    std::fs::write(
        home.join("session_index.jsonl"),
        format!(
            "{}\n",
            serde_json::json!({"sessionId": SESSION_ID, "sessionDir": session_dir})
        ),
    )
    .unwrap();
    std::fs::write(&wire, "").unwrap();
    (home, wire)
}

fn append_kimi_wire(wire: &Path, records: &[serde_json::Value]) {
    use std::io::Write as _;
    let mut file = std::fs::OpenOptions::new().append(true).open(wire).unwrap();
    for record in records {
        writeln!(file, "{record}").unwrap();
    }
}

/// A normal agent turn, as a prompt of ours opens it.
fn kimi_wire_prompt_turn(turn_id: u64, time: i64) -> serde_json::Value {
    serde_json::json!({
        "type": "turn.prompt",
        "agentId": "main",
        "turnId": turn_id,
        "trigger": "normal",
        "origin": {"kind": "user"},
        "time": time,
    })
}

/// A turn opener that carries no origin, as `turn.started` does.
fn kimi_wire_started_turn(turn_id: u64, time: i64) -> serde_json::Value {
    serde_json::json!({
        "type": "turn.started",
        "agentId": "main",
        "turnId": turn_id,
        "time": time,
    })
}

/// Kimi's own notification turn, which no ACP prompt owns.
fn kimi_wire_notification_turn(turn_id: u64, time: i64) -> serde_json::Value {
    serde_json::json!({
        "type": "turn.prompt",
        "agentId": "main",
        "turnId": turn_id,
        "trigger": "notify",
        "origin": {
            "kind": "task",
            "taskId": "bash-wire",
            "status": "completed",
            "notificationId": "task:bash-wire:completed",
        },
        "time": time,
    })
}

fn kimi_wire_turn_end(turn_id: u64, failed: bool, time: i64) -> serde_json::Value {
    if failed {
        serde_json::json!({
            "type": "turn.ended",
            "agentId": "main",
            "turnId": turn_id,
            "reason": "failed",
            "error": {"message": "provider refused the request", "code": "internal"},
            "time": time,
        })
    } else {
        serde_json::json!({
            "type": "turn.ended",
            "agentId": "main",
            "turnId": turn_id,
            "reason": "completed",
            "time": time,
        })
    }
}

fn kimi_native_test_relay(root: PathBuf) -> DurableRelay {
    let mut durable = DurableRelay::open(root, SESSION_ID, "1.0.0").unwrap();
    durable.set_harness_turn_policy(crate::relay::HarnessTurnPolicy::KimiNative);
    durable.set_background_work_policy(BackgroundWorkPolicy::KimiTasks);
    durable.set_turn_verdict_harness(HarnessKind::Kimi);
    durable.set_acp_ready(true);
    durable
        .record_observation(RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    durable
}

/// Release the native turns a monitor buffers until the relay records the
/// opened session, exactly as the first non-startup prepared event does.
async fn flush_kimi_startup_turns(
    monitor: unix::KimiTaskMonitor,
    relay: &Arc<RelayCell>,
) -> unix::KimiTaskMonitor {
    let mut monitor = Some(monitor);
    let mut event = RuntimeEvent::SessionConfigured {
        config_options: Vec::new(),
    };
    unix::prepare_kimi_runtime_event(&mut monitor, relay, &mut event)
        .await
        .unwrap();
    monitor.expect("the monitor stays attached")
}

#[tokio::test]
async fn kimi_native_wire_turn_opens_and_settles_the_relay_turn() {
    let temp = tempfile::tempdir().unwrap();
    let (home, wire) = kimi_wire_fixture(&temp);
    let relay = Arc::new(RelayCell::new(kimi_native_test_relay(
        temp.path().join("relay"),
    )));
    let mut monitor = unix::KimiTaskMonitor::new(Ok(home));
    monitor.attach(SESSION_ID.into(), &relay).await.unwrap();
    let mut monitor = flush_kimi_startup_turns(monitor, &relay).await;
    assert!(
        relay
            .read(move |relay| relay.operational_state().harness_turn.is_none())
            .await
    );

    append_kimi_wire(&wire, &[kimi_wire_notification_turn(1, 1_000)]);
    monitor.refresh(&relay, true).await.unwrap();
    {
        let state = relay_test_snapshot(&relay).await;
        assert!(
            state.operational_state().harness_turn.is_some(),
            "the driverless wire turn opens a harness turn"
        );
        assert!(state.turn_in_progress());
        assert!(!state.operational_state().safe_to_replace(HarnessKind::Kimi));
        let events = state.events_after(0, RELAY_EVENT_GENESIS_DIGEST).unwrap();
        assert_eq!(
            events
                .iter()
                .filter(|event| matches!(
                    event.observation,
                    RelayObservation::HarnessTurnStarted { .. }
                ))
                .count(),
            1
        );
    }

    append_kimi_wire(&wire, &[kimi_wire_turn_end(1, false, 1_100)]);
    monitor.refresh(&relay, true).await.unwrap();
    let state = relay_test_snapshot(&relay).await;
    assert!(state.operational_state().harness_turn.is_none());
    assert_eq!(
        state.operational_state().execution,
        RelayExecutionState::Idle
    );
    let events = state.events_after(0, RELAY_EVENT_GENESIS_DIGEST).unwrap();
    let settled: Vec<_> = events
        .iter()
        .filter(|event| {
            matches!(
                &event.observation,
                RelayObservation::HarnessTurnSettled {
                    origin: Some(origin),
                    autonomous: Some(turn),
                    ..
                } if origin == "kimi" && turn.stop_reason == "end_turn"
            )
        })
        .collect();
    assert_eq!(settled.len(), 1);
}

#[tokio::test]
async fn kimi_native_wire_failure_settles_with_the_error_stop_reason() {
    let temp = tempfile::tempdir().unwrap();
    let (home, wire) = kimi_wire_fixture(&temp);
    let relay = Arc::new(RelayCell::new(kimi_native_test_relay(
        temp.path().join("relay"),
    )));
    let mut monitor = unix::KimiTaskMonitor::new(Ok(home));
    monitor.attach(SESSION_ID.into(), &relay).await.unwrap();
    let mut monitor = flush_kimi_startup_turns(monitor, &relay).await;
    append_kimi_wire(&wire, &[kimi_wire_notification_turn(1, 1_000)]);
    monitor.refresh(&relay, true).await.unwrap();
    append_kimi_wire(&wire, &[kimi_wire_turn_end(1, true, 1_100)]);
    monitor.refresh(&relay, true).await.unwrap();
    let state = relay_test_snapshot(&relay).await;
    assert!(state.operational_state().harness_turn.is_none());
    let events = state.events_after(0, RELAY_EVENT_GENESIS_DIGEST).unwrap();
    assert!(events.iter().any(|event| matches!(
        &event.observation,
        RelayObservation::HarnessTurnSettled {
            origin: Some(origin),
            autonomous: Some(turn),
            ..
        } if origin == "kimi" && turn.stop_reason == "error"
    )));
}

#[tokio::test]
async fn kimi_native_wire_replacement_batch_settles_then_opens_in_order() {
    let temp = tempfile::tempdir().unwrap();
    let (home, wire) = kimi_wire_fixture(&temp);
    let relay = Arc::new(RelayCell::new(kimi_native_test_relay(
        temp.path().join("relay"),
    )));
    let mut monitor = unix::KimiTaskMonitor::new(Ok(home));
    monitor.attach(SESSION_ID.into(), &relay).await.unwrap();
    let mut monitor = flush_kimi_startup_turns(monitor, &relay).await;
    append_kimi_wire(&wire, &[kimi_wire_notification_turn(1, 1_000)]);
    monitor.refresh(&relay, true).await.unwrap();
    let first = {
        let state = relay_test_snapshot(&relay).await;
        state
            .events_after(0, RELAY_EVENT_GENESIS_DIGEST)
            .unwrap()
            .iter()
            .filter(|event| {
                matches!(
                    event.observation,
                    RelayObservation::HarnessTurnStarted { .. }
                )
            })
            .map(|event| event.ordinal)
            .next_back()
            .expect("the notification turn started")
    };
    relay
        .write(move |relay| submit(relay, "queued-followup", prompt("next")))
        .await;

    // One append batch: Kimi's notification turn ends and the deferred
    // mailbox-wake input opens a normal turn of its own.
    append_kimi_wire(
        &wire,
        &[
            kimi_wire_turn_end(1, false, 1_100),
            kimi_wire_prompt_turn(2, 1_101),
        ],
    );
    monitor.refresh(&relay, true).await.unwrap();
    let state = relay_test_snapshot(&relay).await;
    let events = state.events_after(0, RELAY_EVENT_GENESIS_DIGEST).unwrap();
    let settled_ordinal = events
        .iter()
        .find(|event| {
            matches!(
                &event.observation,
                RelayObservation::HarnessTurnSettled { autonomous: Some(turn), .. }
                    if turn.start_ordinal == first
            )
        })
        .expect("the notification turn settled")
        .ordinal;
    let started_ordinal = events
        .iter()
        .filter(|event| {
            matches!(
                event.observation,
                RelayObservation::HarnessTurnStarted { .. }
            )
        })
        .map(|event| event.ordinal)
        .max()
        .expect("the deferred turn started");
    assert!(settled_ordinal < started_ordinal);
    assert!(
        state.operational_state().harness_turn.is_some(),
        "the deferred turn is the open harness turn"
    );
    assert!(state.turn_in_progress());
    drop(state);
    assert_eq!(
        relay
            .read(move |relay| relay.operational_state().queued_prompts[0]
                .command_id
                .clone())
            .await,
        "queued-followup"
    );
    assert!(
        relay
            .write(move |relay| relay.claim_pending_commands(true).unwrap().is_empty())
            .await,
        "queued work must wait for the deferred turn to settle"
    );
}

#[tokio::test]
async fn kimi_native_prompt_boundary_holds_the_wire_successor() {
    let temp = tempfile::tempdir().unwrap();
    let (home, wire) = kimi_wire_fixture(&temp);
    let mut durable = kimi_native_test_relay(temp.path().join("relay"));
    submit(&mut durable, "wake-prompt", prompt("wake"));
    assert_eq!(durable.claim_pending_commands(true).unwrap().len(), 1);
    let started = durable
        .operational_state()
        .active_prompt
        .unwrap()
        .started_at_ms;
    let relay = Arc::new(RelayCell::new(durable));
    let mut monitor = Some(unix::KimiTaskMonitor::new(Ok(home)));
    monitor
        .as_mut()
        .unwrap()
        .attach(SESSION_ID.into(), &relay)
        .await
        .unwrap();
    // An earlier poll sees the prompt's own turn open.
    append_kimi_wire(&wire, &[kimi_wire_prompt_turn(1, started)]);
    monitor
        .as_mut()
        .unwrap()
        .refresh(&relay, true)
        .await
        .unwrap();
    assert!(
        relay
            .read(move |relay| relay.operational_state().harness_turn.is_none())
            .await
    );
    // The prompt's turn ends and Kimi's successor opens before the ACP response.
    append_kimi_wire(
        &wire,
        &[
            kimi_wire_turn_end(1, false, started + 10),
            kimi_wire_notification_turn(2, started + 11),
        ],
    );
    let mut event = RuntimeEvent::PromptFinished {
        request_id: "wake-prompt".into(),
        stop_reason: "end_turn".into(),
        usage: None,
        diagnostic: None,
    };
    unix::prepare_kimi_runtime_event(&mut monitor, &relay, &mut event)
        .await
        .unwrap();
    {
        let state = relay_test_snapshot(&relay).await;
        assert!(
            state.operational_state().harness_turn.is_none(),
            "the successor stays held until the prompt boundary"
        );
        assert!(
            !state
                .events_after(0, RELAY_EVENT_GENESIS_DIGEST)
                .unwrap()
                .iter()
                .any(|event| matches!(
                    event.observation,
                    RelayObservation::HarnessTurnStarted { .. }
                )),
            "the held successor must not be journaled before the boundary"
        );
    }
    unix::record_runtime_event(&relay, &mut BTreeMap::new(), event).unwrap();
    let state = relay_test_snapshot(&relay).await;
    assert!(
        state.operational_state().harness_turn.is_some(),
        "the held successor opens after Completion"
    );
    let events = state.events_after(0, RELAY_EVENT_GENESIS_DIGEST).unwrap();
    let completed = events
        .iter()
        .find(|event| {
            matches!(
                &event.observation,
                RelayObservation::CommandCompleted {
                    command_id,
                    ..
                } if command_id == "wake-prompt"
            )
        })
        .expect("the prompt completion is journaled")
        .ordinal;
    let started = events
        .iter()
        .filter(|event| {
            matches!(
                event.observation,
                RelayObservation::HarnessTurnStarted { .. }
            )
        })
        .map(|event| event.ordinal)
        .next_back()
        .expect("the held successor started");
    assert!(started > completed);
}

fn kimi_wire_task_record(kind: &str, task_id: &str, time: i64) -> serde_json::Value {
    serde_json::json!({
        "type": format!("task.{kind}"),
        "agentId": "main",
        "info": {
            "taskId": task_id,
            "description": "background build",
            "status": if kind == "started" { "running" } else { "completed" },
            "detached": true,
            "startedAt": time,
            "endedAt": if kind == "terminated" { serde_json::Value::from(time + 1) } else { serde_json::Value::Null },
            "kind": "process",
            "agentId": "main",
        },
        "time": time,
    })
}

fn kimi_wire_notification_turn_for(task_id: &str, turn_id: u64, time: i64) -> serde_json::Value {
    serde_json::json!({
        "type": "turn.prompt",
        "agentId": "main",
        "turnId": turn_id,
        "trigger": "notify",
        "origin": {
            "kind": "task",
            "taskId": task_id,
            "status": "completed",
            "notificationId": format!("task:{task_id}:completed"),
        },
        "time": time,
    })
}

#[tokio::test]
async fn kimi_native_wire_task_that_starts_and_ends_between_scans_arms_the_gap() {
    let temp = tempfile::tempdir().unwrap();
    let (home, wire) = kimi_wire_fixture(&temp);
    let relay = Arc::new(RelayCell::new(kimi_native_test_relay(
        temp.path().join("relay"),
    )));
    let mut monitor = unix::KimiTaskMonitor::new(Ok(home));
    monitor.attach(SESSION_ID.into(), &relay).await.unwrap();
    let mut monitor = flush_kimi_startup_turns(monitor, &relay).await;

    // Both records arrive in one incremental append; the task level never
    // contains the task, so only the follower's fresh termination reports it.
    append_kimi_wire(
        &wire,
        &[
            kimi_wire_task_record("started", "bash-one-scan", 1_000),
            kimi_wire_task_record("terminated", "bash-one-scan", 1_001),
        ],
    );
    monitor.refresh(&relay, true).await.unwrap();
    {
        let state = relay_test_snapshot(&relay).await;
        assert!(state.operational_state().background_commands.is_empty());
        assert!(
            state.operational_state().task_settled_at_ms.is_some(),
            "the between-scans termination arms its notification gap"
        );
        assert!(state.operational_state().harness_turn.is_none());
    }

    append_kimi_wire(
        &wire,
        &[kimi_wire_notification_turn_for("bash-one-scan", 1, 1_002)],
    );
    monitor.refresh(&relay, true).await.unwrap();
    let state = relay_test_snapshot(&relay).await;
    assert!(
        state.operational_state().harness_turn.is_some(),
        "the matching notification turn opens"
    );
    assert!(
        state.operational_state().task_settled_at_ms.is_none(),
        "the notification turn answers the termination"
    );
}

#[tokio::test]
async fn kimi_native_wire_split_started_then_origin_is_held() {
    let temp = tempfile::tempdir().unwrap();
    let (home, wire) = kimi_wire_fixture(&temp);
    let mut durable = kimi_native_test_relay(temp.path().join("relay"));
    submit(&mut durable, "wake-prompt", prompt("wake"));
    assert_eq!(durable.claim_pending_commands(true).unwrap().len(), 1);
    let started = durable
        .operational_state()
        .active_prompt
        .unwrap()
        .started_at_ms;
    let relay = Arc::new(RelayCell::new(durable));
    let mut monitor = Some(unix::KimiTaskMonitor::new(Ok(home)));
    monitor
        .as_mut()
        .unwrap()
        .attach(SESSION_ID.into(), &relay)
        .await
        .unwrap();
    // The turn is announced first with no origin (normal ownership).
    append_kimi_wire(&wire, &[kimi_wire_started_turn(1, started)]);
    monitor
        .as_mut()
        .unwrap()
        .refresh(&relay, true)
        .await
        .unwrap();
    {
        let state = relay_test_snapshot(&relay).await;
        assert!(state.operational_state().harness_turn.is_none());
        assert!(
            !state
                .events_after(0, RELAY_EVENT_GENESIS_DIGEST)
                .unwrap()
                .iter()
                .any(|event| matches!(
                    event.observation,
                    RelayObservation::HarnessTurnStarted { .. }
                ))
        );
    }
    // The notification `turn.prompt` for the same identity upgrades the split
    // announcement; it must be held, not left prompt-owned.
    append_kimi_wire(&wire, &[kimi_wire_notification_turn(1, started)]);
    monitor
        .as_mut()
        .unwrap()
        .refresh(&relay, true)
        .await
        .unwrap();
    {
        let state = relay_test_snapshot(&relay).await;
        assert!(state.operational_state().harness_turn.is_none());
        assert!(
            !state
                .events_after(0, RELAY_EVENT_GENESIS_DIGEST)
                .unwrap()
                .iter()
                .any(|event| matches!(
                    event.observation,
                    RelayObservation::HarnessTurnStarted { .. }
                ))
        );
    }
    let mut event = RuntimeEvent::PromptFinished {
        request_id: "wake-prompt".into(),
        stop_reason: "end_turn".into(),
        usage: None,
        diagnostic: None,
    };
    unix::prepare_kimi_runtime_event(&mut monitor, &relay, &mut event)
        .await
        .unwrap();
    unix::record_runtime_event(&relay, &mut BTreeMap::new(), event).unwrap();
    let state = relay_test_snapshot(&relay).await;
    assert!(
        state.operational_state().harness_turn.is_some(),
        "the split notification turn opens after the boundary"
    );
    let events = state.events_after(0, RELAY_EVENT_GENESIS_DIGEST).unwrap();
    let completed = events
        .iter()
        .find(|event| {
            matches!(
                &event.observation,
                RelayObservation::CommandCompleted {
                    command_id,
                    ..
                } if command_id == "wake-prompt"
            )
        })
        .expect("the prompt completion is journaled")
        .ordinal;
    let started_ordinal = events
        .iter()
        .filter(|event| {
            matches!(
                event.observation,
                RelayObservation::HarnessTurnStarted { .. }
            )
        })
        .map(|event| event.ordinal)
        .next_back()
        .expect("the held successor started");
    assert!(started_ordinal > completed);
}

#[tokio::test]
async fn kimi_native_first_scan_holds_an_already_open_notification_turn() {
    let temp = tempfile::tempdir().unwrap();
    let (home, wire) = kimi_wire_fixture(&temp);
    let mut durable = kimi_native_test_relay(temp.path().join("relay"));
    submit(&mut durable, "wake-prompt", prompt("wake"));
    assert_eq!(durable.claim_pending_commands(true).unwrap().len(), 1);
    let started = durable
        .operational_state()
        .active_prompt
        .unwrap()
        .started_at_ms;
    // Kimi already opened its notification turn before the monitor's first
    // scan, so the complete scan materializes it as baseline.
    append_kimi_wire(&wire, &[kimi_wire_notification_turn(1, started)]);
    let relay = Arc::new(RelayCell::new(durable));
    let mut monitor = Some(unix::KimiTaskMonitor::new(Ok(home)));
    monitor
        .as_mut()
        .unwrap()
        .attach(SESSION_ID.into(), &relay)
        .await
        .unwrap();
    {
        let state = relay_test_snapshot(&relay).await;
        assert!(state.operational_state().harness_turn.is_none());
        assert!(
            !state
                .events_after(0, RELAY_EVENT_GENESIS_DIGEST)
                .unwrap()
                .iter()
                .any(|event| matches!(
                    event.observation,
                    RelayObservation::HarnessTurnStarted { .. }
                ))
        );
    }
    let mut event = RuntimeEvent::PromptFinished {
        request_id: "wake-prompt".into(),
        stop_reason: "end_turn".into(),
        usage: None,
        diagnostic: None,
    };
    unix::prepare_kimi_runtime_event(&mut monitor, &relay, &mut event)
        .await
        .unwrap();
    unix::record_runtime_event(&relay, &mut BTreeMap::new(), event).unwrap();
    let state = relay_test_snapshot(&relay).await;
    assert!(
        state.operational_state().harness_turn.is_some(),
        "the first-scan baseline successor opens after the boundary"
    );
    let events = state.events_after(0, RELAY_EVENT_GENESIS_DIGEST).unwrap();
    let completed = events
        .iter()
        .find(|event| {
            matches!(
                &event.observation,
                RelayObservation::CommandCompleted {
                    command_id,
                    ..
                } if command_id == "wake-prompt"
            )
        })
        .expect("the prompt completion is journaled")
        .ordinal;
    let started_ordinal = events
        .iter()
        .filter(|event| {
            matches!(
                event.observation,
                RelayObservation::HarnessTurnStarted { .. }
            )
        })
        .map(|event| event.ordinal)
        .next_back()
        .expect("the held successor started");
    assert!(started_ordinal > completed);
}

#[tokio::test]
async fn kimi_native_termination_and_opener_in_one_scan_leave_no_idle_gap() {
    let temp = tempfile::tempdir().unwrap();
    let (home, wire) = kimi_wire_fixture(&temp);
    let task_started = serde_json::json!({
        "type": "task.started",
        "agentId": "main",
        "info": {
            "taskId": "bash-wire",
            "description": "background build",
            "status": "running",
            "detached": true,
            "startedAt": 900,
            "kind": "process",
            "agentId": "main",
        }
    });
    append_kimi_wire(&wire, &[task_started]);
    let relay = Arc::new(RelayCell::new(kimi_native_test_relay(
        temp.path().join("relay"),
    )));
    let mut monitor = unix::KimiTaskMonitor::new(Ok(home));
    monitor.attach(SESSION_ID.into(), &relay).await.unwrap();
    let mut monitor = flush_kimi_startup_turns(monitor, &relay).await;
    assert_eq!(
        relay
            .read(move |relay| relay.operational_state().background_commands.len())
            .await,
        1
    );

    append_kimi_wire(
        &wire,
        &[
            serde_json::json!({
                "type": "task.terminated",
                "agentId": "main",
                "info": {
                    "taskId": "bash-wire",
                    "status": "completed",
                    "detached": true,
                    "startedAt": 900,
                    "endedAt": 1_000,
                    "kind": "process",
                    "agentId": "main",
                }
            }),
            kimi_wire_notification_turn(1, 1_001),
        ],
    );
    monitor.refresh(&relay, true).await.unwrap();
    let state = relay_test_snapshot(&relay).await;
    assert!(
        state.operational_state().harness_turn.is_some(),
        "the notification turn is open when the tasks report empty"
    );
    assert!(state.operational_state().background_commands.is_empty());
    assert!(
        relay
            .read(|state| state.activity_facts().task_settled_at_ms.is_none())
            .await,
        "the open turn covers the terminated task, so no imminent window is needed"
    );
    assert_eq!(
        state
            .events_after(0, RELAY_EVENT_GENESIS_DIGEST)
            .unwrap()
            .iter()
            .filter(|event| matches!(
                event.observation,
                RelayObservation::HarnessTurnStarted { .. }
            ))
            .count(),
        1
    );
}

#[tokio::test]
async fn kimi_native_task_monitor_follows_newest_session_index_wire() {
    let temp = tempfile::tempdir().unwrap();
    let home = temp.path().join("kimi");
    let old_session = home.join("sessions/old").join(SESSION_ID);
    let new_session = home.join("sessions/new").join(SESSION_ID);
    for (session_dir, task_ids) in [
        (&old_session, &["old-agent"][..]),
        (&new_session, &["new-agent", "second-agent"][..]),
    ] {
        let wire = session_dir.join("agents/main/wire.jsonl");
        std::fs::create_dir_all(wire.parent().unwrap()).unwrap();
        std::fs::write(
            session_dir.join("state.json"),
            serde_json::json!({"id": SESSION_ID}).to_string(),
        )
        .unwrap();
        let records = task_ids
            .iter()
            .map(|task_id| {
                serde_json::json!({
                    "type": "task.started",
                    "agentId": "main",
                    "info": {
                        "taskId": task_id,
                        "description": task_id,
                        "status": "running",
                        "detached": true,
                        "startedAt": 1234,
                        "kind": "agent",
                        "agentId": "agent"
                    }
                })
                .to_string()
            })
            .collect::<Vec<_>>();
        std::fs::write(&wire, format!("{}\n", records.join("\n"))).unwrap();
    }
    std::fs::write(
        home.join("session_index.jsonl"),
        format!(
            "{}\n",
            serde_json::json!({"sessionId": SESSION_ID, "sessionDir": old_session})
        ),
    )
    .unwrap();

    let mut durable = DurableRelay::open(temp.path().join("relay"), SESSION_ID, "1.0.0").unwrap();
    durable.set_background_work_policy(BackgroundWorkPolicy::KimiTasks);
    durable
        .record_observation(RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    let relay = Arc::new(RelayCell::new(durable));
    let mut monitor = unix::KimiTaskMonitor::new(Ok(home.clone()));
    monitor.attach(SESSION_ID.into(), &relay).await.unwrap();
    assert_eq!(
        relay
            .read(move |relay| relay.operational_state().native_agent_count)
            .await,
        1
    );

    std::fs::write(
        home.join("session_index.jsonl"),
        format!(
            "{}\n{}\n",
            serde_json::json!({"sessionId": SESSION_ID, "sessionDir": old_session}),
            serde_json::json!({"sessionId": SESSION_ID, "sessionDir": new_session}),
        ),
    )
    .unwrap();
    monitor.refresh(&relay, true).await.unwrap();

    let state = relay.read(move |relay| relay.operational_state()).await;
    assert!(state.background_commands.is_empty());
    assert_eq!(state.native_agent_count, 2);
}

#[tokio::test]
async fn kimi_native_task_monitor_retains_tasks_and_deduplicates_failure_warning() {
    let temp = tempfile::tempdir().unwrap();
    let home = temp.path().join("kimi");
    let session_dir = home.join("sessions/workspace").join(SESSION_ID);
    let wire = session_dir.join("agents/main/wire.jsonl");
    std::fs::create_dir_all(wire.parent().unwrap()).unwrap();
    std::fs::write(
        session_dir.join("state.json"),
        serde_json::json!({"id": SESSION_ID}).to_string(),
    )
    .unwrap();
    std::fs::write(
        &wire,
        format!(
            "{}\n",
            serde_json::json!({
                "type": "task.started",
                "agentId": "main",
                "info": {
                    "taskId": "agent-1",
                    "description": "still running",
                    "status": "running",
                    "detached": true,
                    "startedAt": 1234,
                    "kind": "agent",
                    "agentId": "agent"
                }
            })
        ),
    )
    .unwrap();
    std::fs::write(
        home.join("session_index.jsonl"),
        format!(
            "{}\n",
            serde_json::json!({"sessionId": SESSION_ID, "sessionDir": session_dir})
        ),
    )
    .unwrap();

    let mut durable = DurableRelay::open(temp.path().join("relay"), SESSION_ID, "1.0.0").unwrap();
    durable.set_background_work_policy(BackgroundWorkPolicy::KimiTasks);
    durable
        .record_observation(RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    let relay = Arc::new(RelayCell::new(durable));
    let mut monitor = unix::KimiTaskMonitor::new(Ok(home.clone()));
    monitor.attach(SESSION_ID.into(), &relay).await.unwrap();
    std::fs::remove_file(home.join("session_index.jsonl")).unwrap();

    monitor.refresh(&relay, true).await.unwrap();
    let after_failure = relay.read(move |relay| relay.operational_state()).await;
    assert!(after_failure.background_commands.is_empty());
    assert_eq!(after_failure.native_agent_count, 1);
    assert_eq!(after_failure.background_work_known, Some(false));
    assert!(!after_failure.safe_to_replace(HarnessKind::Kimi));

    monitor.refresh(&relay, true).await.unwrap();
    let warning_count = relay
        .read(move |relay| {
            relay
                .events_after(0, RELAY_EVENT_GENESIS_DIGEST)
                .unwrap()
                .iter()
                .filter(|event| {
                    matches!(
                        &event.observation,
                        RelayObservation::Warning { message }
                            if message.starts_with("Kimi background task tracking is unavailable;")
                    )
                })
                .count()
        })
        .await;
    assert_eq!(warning_count, 1);
}

#[tokio::test]
async fn offline_prompt_queue_runs_serially_without_a_controller() {
    let temp = tempfile::tempdir().unwrap();
    let mut durable = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    submit(&mut durable, "prompt-1", prompt("first"));
    submit(&mut durable, "prompt-2", prompt("second"));
    let relay = Arc::new(RelayCell::new(durable));
    let (event_tx, event_rx) = runtime_event_channel();
    let (wake_tx, wake_rx) = mpsc::channel(1);
    let (command_tx, mut command_rx) = mpsc::channel(4);
    let coordinator = mj_core::runtime::spawn(run_relay_coordinator(
        relay.clone(),
        event_rx,
        wake_rx,
        command_tx,
    ));
    event_tx
        .send(RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();

    let first = tokio::time::timeout(std::time::Duration::from_secs(1), command_rx.recv())
        .await
        .unwrap()
        .unwrap();
    assert_prompt(first, "prompt-1", "first");
    event_tx
        .send(RuntimeEvent::PromptFinished {
            diagnostic: None,
            request_id: "prompt-1".into(),
            stop_reason: "end_turn".into(),
            usage: None,
        })
        .unwrap();
    let second = tokio::time::timeout(std::time::Duration::from_secs(1), command_rx.recv())
        .await
        .unwrap()
        .unwrap();
    assert_prompt(second, "prompt-2", "second");
    assert_eq!(
        relay
            .read(move |relay| relay
                .operational_state()
                .active_prompt
                .as_ref()
                .map(|prompt| prompt.command_id.clone()))
            .await,
        Some("prompt-2".into())
    );

    event_tx
        .send(RuntimeEvent::CommandRejected {
            request_id: "prompt-2".into(),
            message: "test shutdown".into(),
            reason: mj_core::event_outcome::OutcomeReason::AdmissionRejected,
        })
        .unwrap();
    drop(event_tx);
    drop(wake_tx);
    coordinator.await.unwrap().unwrap();
}

#[tokio::test]
async fn config_during_a_prompt_waits_but_cancel_dispatches_immediately() {
    let temp = tempfile::tempdir().unwrap();
    let mut durable = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    submit(&mut durable, "active-prompt", prompt("running"));
    let relay = Arc::new(RelayCell::new(durable));
    let (event_tx, event_rx) = runtime_event_channel();
    let (wake_tx, wake_rx) = mpsc::channel(1);
    let (command_tx, mut command_rx) = mpsc::channel(4);
    let coordinator = mj_core::runtime::spawn(run_relay_coordinator(
        relay.clone(),
        event_rx,
        wake_rx,
        command_tx,
    ));
    event_tx
        .send(RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    assert_prompt(command_rx.recv().await.unwrap(), "active-prompt", "running");

    relay
        .write(move |relay| {
            submit(
                relay,
                "config-while-running",
                RelayCommand::SetConfig {
                    key: "model".into(),
                    value: "later".into(),
                },
            )
        })
        .await;
    relay
        .write(move |relay| submit(relay, "cancel-while-running", RelayCommand::Cancel))
        .await;
    wake_coordinator(&wake_tx);
    assert!(matches!(
        tokio::time::timeout(std::time::Duration::from_secs(1), command_rx.recv())
            .await
            .unwrap()
            .unwrap(),
        CommandRequest::Cancel { request_id, .. } if request_id == "cancel-while-running"
    ));

    event_tx
        .send(RuntimeEvent::CancelApplied {
            request_id: "cancel-while-running".into(),
        })
        .unwrap();
    assert!(
        tokio::time::timeout(std::time::Duration::from_millis(25), command_rx.recv())
            .await
            .is_err(),
        "configuration dispatched before the active prompt finished"
    );

    event_tx
        .send(RuntimeEvent::PromptFinished {
            diagnostic: None,
            request_id: "active-prompt".into(),
            stop_reason: "cancelled".into(),
            usage: None,
        })
        .unwrap();
    assert!(matches!(
        tokio::time::timeout(std::time::Duration::from_secs(1), command_rx.recv())
            .await
            .unwrap()
            .unwrap(),
        CommandRequest::SetConfig { request_id, .. } if request_id == "config-while-running"
    ));
    event_tx
        .send(RuntimeEvent::CommandRejected {
            request_id: "config-while-running".into(),
            message: "test shutdown".into(),
            reason: mj_core::event_outcome::OutcomeReason::AdmissionRejected,
        })
        .unwrap();
    event_tx.send(RuntimeEvent::Stopped).unwrap();
    drop(event_tx);
    drop(wake_tx);
    coordinator.await.unwrap().unwrap();
}

#[tokio::test]
async fn cancel_turn_interrupts_a_running_prompt_without_steering_or_cutting_a_checkpoint() {
    let temp = tempfile::tempdir().unwrap();
    let mut durable = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    submit(&mut durable, "active-prompt", prompt("running"));
    let relay = Arc::new(RelayCell::new(durable));
    let (event_tx, event_rx) = runtime_event_channel();
    let (wake_tx, wake_rx) = mpsc::channel(1);
    let (command_tx, mut command_rx) = mpsc::channel(4);
    let coordinator = mj_core::runtime::spawn(run_relay_coordinator(
        relay.clone(),
        event_rx,
        wake_rx,
        command_tx,
    ));
    event_tx
        .send(RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    assert_prompt(command_rx.recv().await.unwrap(), "active-prompt", "running");

    relay
        .write(move |relay| {
            submit(
                relay,
                "pending-checkpoint",
                RelayCommand::BeginCheckpoint {
                    reason: None,
                    preserves_uncertain_steering: false,
                },
            )
        })
        .await;
    relay
        .write(move |relay| submit(relay, "queued-prompt", prompt("leave queued")))
        .await;
    relay
        .write(move |relay| submit(relay, "cancel-turn", RelayCommand::CancelTurn))
        .await;
    wake_coordinator(&wake_tx);

    assert!(matches!(
        command_rx.recv().await.unwrap(),
        CommandRequest::Cancel {
            request_id,
            steering_prompt: None,
        } if request_id == "cancel-turn"
    ));
    event_tx
        .send(RuntimeEvent::CancelApplied {
            request_id: "cancel-turn".into(),
        })
        .unwrap();
    wait_until_async(
        || async {
            let (state, cancel_completed) = relay
                .read(|relay| {
                    let state = relay.operational_state();
                    let cancel_completed = relay
                        .events_after(0, RELAY_EVENT_GENESIS_DIGEST)
                        .unwrap()
                        .iter()
                        .any(|event| {
                            matches!(
                                &event.observation,
                                RelayObservation::CommandCompleted {
                                    command_id,
                                    outcome: mj_core::relay::RelayCommandOutcome::Cancelled,
                                 ..} if command_id == "cancel-turn"
                            )
                        });
                    (state, cancel_completed)
                })
                .await;
            cancel_completed
                && state.active_prompt.is_some()
                && state
                    .queued_prompts
                    .iter()
                    .any(|queued| queued.command_id == "queued-prompt")
                && state.checkpoint_barrier.is_none()
        },
        "CancelApplied did not complete without admitting the pending checkpoint",
    )
    .await;

    event_tx
        .send(RuntimeEvent::PromptFinished {
            diagnostic: None,
            request_id: "active-prompt".into(),
            stop_reason: "cancelled".into(),
            usage: None,
        })
        .unwrap();
    wait_for_relay_state(&relay, |state| {
        state.active_prompt.is_none() && state.checkpoint_ready.is_some()
    })
    .await;
    assert!(
        relay
            .read(move |relay| relay
                .operational_state()
                .queued_prompts
                .iter()
                .any(|queued| queued.command_id == "queued-prompt"))
            .await
    );

    event_tx.send(RuntimeEvent::Stopped).unwrap();
    drop(event_tx);
    drop(wake_tx);
    coordinator.await.unwrap().unwrap();
}

#[tokio::test(start_paused = true)]
async fn proxy_transport_does_not_expire_an_idle_connection() {
    let (mut controller, proxy_client) = tokio::io::duplex(1024);
    let (proxy_relay, mut relay_peer) = tokio::io::duplex(1024);
    let (client_read, client_write) = tokio::io::split(proxy_client);
    let (relay_read, relay_write) = tokio::io::split(proxy_relay);
    let proxy = mj_core::runtime::spawn(unix::forward_proxy_streams(
        client_read,
        client_write,
        relay_read,
        relay_write,
    ));

    controller.write_all(b"request").await.unwrap();
    let mut request = [0_u8; 7];
    relay_peer.read_exact(&mut request).await.unwrap();
    assert_eq!(&request, b"request");
    relay_peer.write_all(b"response").await.unwrap();
    let mut response = [0_u8; 8];
    controller.read_exact(&mut response).await.unwrap();
    assert_eq!(&response, b"response");

    tokio::time::advance(std::time::Duration::from_secs(16 * 60)).await;
    tokio::task::yield_now().await;
    assert!(!proxy.is_finished(), "idle proxy connection expired");

    controller.write_all(b"another").await.unwrap();
    let mut request = [0_u8; 7];
    relay_peer.read_exact(&mut request).await.unwrap();
    assert_eq!(&request, b"another");
    relay_peer.write_all(b"answer!!").await.unwrap();
    let mut response = [0_u8; 8];
    controller.read_exact(&mut response).await.unwrap();
    assert_eq!(&response, b"answer!!");

    drop(relay_peer);
    drop(controller);
    proxy.await.unwrap().unwrap();
}

#[tokio::test(start_paused = true)]
async fn proxy_transport_expires_while_waiting_for_its_first_request() {
    let (_controller, proxy_client) = tokio::io::duplex(1024);
    let (proxy_relay, _relay_peer) = tokio::io::duplex(1024);
    let (client_read, client_write) = tokio::io::split(proxy_client);
    let (relay_read, relay_write) = tokio::io::split(proxy_relay);
    let proxy = mj_core::runtime::spawn(unix::forward_proxy_streams(
        client_read,
        client_write,
        relay_read,
        relay_write,
    ));

    tokio::time::advance(unix::PROXY_INITIAL_INPUT_TIMEOUT).await;
    proxy
        .await
        .expect("proxy task stopped cleanly")
        .expect("pre-handshake proxy timeout is clean shutdown");
}

#[tokio::test]
async fn prompt_dispatch_preserves_the_complete_acp_content_vector() {
    let temp = tempfile::tempdir().unwrap();
    let content = vec![
        ContentBlock::Text(TextContent::new("first block")),
        ContentBlock::Text(TextContent::new("second block")),
    ];
    let mut durable = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    submit(
        &mut durable,
        "prompt-blocks",
        RelayCommand::Prompt {
            prompt: content.clone(),
        },
    );
    let relay = Arc::new(RelayCell::new(durable));
    let (event_tx, event_rx) = runtime_event_channel();
    let (wake_tx, wake_rx) = mpsc::channel(1);
    let (command_tx, mut command_rx) = mpsc::channel(1);
    let coordinator =
        mj_core::runtime::spawn(run_relay_coordinator(relay, event_rx, wake_rx, command_tx));
    event_tx
        .send(RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();

    let CommandRequest::Prompt { request_id, prompt } = command_rx.recv().await.unwrap() else {
        panic!("expected ACP prompt command");
    };
    assert_eq!(request_id, "prompt-blocks");
    assert_eq!(prompt, content);

    event_tx
        .send(RuntimeEvent::CommandRejected {
            request_id: "prompt-blocks".into(),
            message: "test shutdown".into(),
            reason: mj_core::event_outcome::OutcomeReason::AdmissionRejected,
        })
        .unwrap();
    drop(event_tx);
    drop(wake_tx);
    coordinator.await.unwrap().unwrap();
}

#[tokio::test]
async fn same_priority_queue_entries_dispatch_in_acceptance_order() {
    let temp = tempfile::tempdir().unwrap();
    let mut durable = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    submit(
        &mut durable,
        "z-accepted-first",
        RelayCommand::SetConfig {
            key: "model".into(),
            value: "first".into(),
        },
    );
    submit(
        &mut durable,
        "a-accepted-second",
        RelayCommand::SetConfig {
            key: "model".into(),
            value: "second".into(),
        },
    );
    let relay = Arc::new(RelayCell::new(durable));
    let (event_tx, event_rx) = runtime_event_channel();
    let (wake_tx, wake_rx) = mpsc::channel(1);
    let (command_tx, mut command_rx) = mpsc::channel(2);
    let coordinator =
        mj_core::runtime::spawn(run_relay_coordinator(relay, event_rx, wake_rx, command_tx));
    event_tx
        .send(RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();

    // Queue entries run one at a time, so the second change reaches ACP
    // only after the first is terminal.
    assert!(matches!(
        command_rx.recv().await.unwrap(),
        CommandRequest::SetConfig { request_id, .. }
            if request_id == "z-accepted-first"
    ));
    assert!(
        tokio::time::timeout(std::time::Duration::from_millis(25), command_rx.recv())
            .await
            .is_err(),
        "the queued change dispatched while an earlier one was in flight"
    );
    event_tx
        .send(RuntimeEvent::CommandRejected {
            request_id: "z-accepted-first".into(),
            message: "advance the queue".into(),
            reason: mj_core::event_outcome::OutcomeReason::AdmissionRejected,
        })
        .unwrap();
    assert!(matches!(
        tokio::time::timeout(std::time::Duration::from_secs(1), command_rx.recv())
            .await
            .unwrap()
            .unwrap(),
        CommandRequest::SetConfig { request_id, .. }
            if request_id == "a-accepted-second"
    ));

    event_tx
        .send(RuntimeEvent::CommandRejected {
            request_id: "a-accepted-second".into(),
            message: "test shutdown".into(),
            reason: mj_core::event_outcome::OutcomeReason::AdmissionRejected,
        })
        .unwrap();
    event_tx.send(RuntimeEvent::Stopped).unwrap();
    drop(event_tx);
    drop(wake_tx);
    coordinator.await.unwrap().unwrap();
}

/// The context the relay attached to a claimed prompt goes first, in the
/// block the ACP runtime turns into what each harness receives.
#[test]
fn a_claimed_prompt_carries_its_hidden_context_first() {
    let user = ContentBlock::Text(TextContent::new("ship it"));
    let claimed = |hidden_prompt_context: Option<&str>| mj_core::relay::ClaimedRelayCommand {
        command_id: "prompt-1".into(),
        accepted_ordinal: 1,
        command: RelayCommand::Prompt {
            prompt: vec![user.clone()],
        },
        hidden_prompt_context: hidden_prompt_context.map(str::to_owned),
        quota_interrupted_input: Vec::new(),
        steering_prompt: None,
    };
    let prompt_of = |claimed| match unix::acp_command(&claimed) {
        Some(CommandRequest::Prompt { prompt, .. }) => prompt,
        other => panic!("{other:?}"),
    };

    assert_eq!(
        prompt_of(claimed(Some(
            "<mj-project-memory>notes</mj-project-memory>"
        ))),
        vec![
            crate::acp::hidden_context_block("<mj-project-memory>notes</mj-project-memory>".into()),
            user.clone(),
        ]
    );
    assert_eq!(prompt_of(claimed(None)), vec![user.clone()]);
}

#[tokio::test]
async fn dispatch_batch_does_not_outgrow_the_bounded_acp_command_channel() {
    let temp = tempfile::tempdir().unwrap();
    let mut durable = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    // A prompt and the cancel that targets it are both claimable at once,
    // so only the bounded channel limits the durable batch.
    submit(&mut durable, "prompt-first", prompt("running"));
    submit(&mut durable, "cancel-second", RelayCommand::Cancel);
    let relay = Arc::new(RelayCell::new(durable));
    let (event_tx, event_rx) = runtime_event_channel();
    let (wake_tx, wake_rx) = mpsc::channel(1);
    let (command_tx, mut command_rx) = mpsc::channel(1);
    let coordinator =
        mj_core::runtime::spawn(run_relay_coordinator(relay, event_rx, wake_rx, command_tx));
    event_tx
        .send(RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();

    assert_prompt(command_rx.recv().await.unwrap(), "prompt-first", "running");
    assert!(
        tokio::time::timeout(std::time::Duration::from_millis(25), command_rx.recv(),)
            .await
            .is_err(),
        "the second command was claimed beyond the channel's durable dispatch capacity"
    );

    event_tx
        .send(RuntimeEvent::CommandRejected {
            request_id: "prompt-first".into(),
            message: "advance the bounded batch".into(),
            reason: mj_core::event_outcome::OutcomeReason::AdmissionRejected,
        })
        .unwrap();
    assert!(matches!(
        tokio::time::timeout(std::time::Duration::from_secs(1), command_rx.recv())
            .await
            .unwrap()
            .unwrap(),
        CommandRequest::Cancel { request_id, .. } if request_id == "cancel-second"
    ));
    event_tx
        .send(RuntimeEvent::CommandRejected {
            request_id: "cancel-second".into(),
            message: "test shutdown".into(),
            reason: mj_core::event_outcome::OutcomeReason::AdmissionRejected,
        })
        .unwrap();
    event_tx.send(RuntimeEvent::Stopped).unwrap();
    drop(event_tx);
    drop(wake_tx);
    coordinator.await.unwrap().unwrap();
}

/// Elicitation answers share the ACP channel with durable commands. They must
/// not steal capacity between dispatch reserving slots and claiming work.
#[tokio::test]
async fn out_of_band_sends_cannot_steal_reserved_dispatch_capacity() {
    const COMMAND_CAPACITY: usize = 2;
    let temp = tempfile::tempdir().unwrap();
    let relay = Arc::new(RelayCell::new(
        DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap(),
    ));
    let (command_tx, mut command_rx) = mpsc::channel(COMMAND_CAPACITY);
    let out_of_band = command_tx.clone();
    let (shell_events, _shell_events_rx) = mpsc::channel(1);
    let mut user_shells = crate::user_shell::UserShellRegistry::new(
        temp.path().to_path_buf(),
        BTreeMap::new(),
        shell_events,
    );

    // Lock before starting dispatch itself. The coordinator also takes this
    // lock before dispatch, so racing its event loop can stall the test before
    // any permits are reserved.
    let (claiming_tx, claiming_rx) = tokio::sync::oneshot::channel();
    let (release_tx, release_rx) = tokio::sync::oneshot::channel();
    let holder_relay = relay.clone();
    let holder = mj_core::runtime::spawn_blocking(move || {
        holder_relay.write_blocking(move |held| {
            submit(held, "prompt-batched", prompt("second turn"));
            submit(held, "cancel-batched", RelayCommand::Cancel);
            claiming_tx
                .send(())
                .expect("the test stopped waiting for the claim");
            // Dropping the sender on a failed assertion also releases the writer.
            let _ = release_rx.blocking_recv();
        });
    });
    let (_event_tx, event_rx) = runtime_event_channel();
    claiming_rx.await.unwrap();
    let dispatch = mj_core::runtime::spawn(async move {
        let mut in_flight = BTreeMap::new();
        let mut checkpoint_watermark = 0;
        unix::dispatch_pending_async(
            &mut checkpoint_watermark,
            &event_rx,
            &relay,
            &command_tx,
            &mut in_flight,
            true,
            &mut user_shells,
        )
        .await
    });
    wait_until(
        || out_of_band.capacity() == 0,
        "dispatch never reserved transport capacity before claiming durable work",
    )
    .await;

    let out_of_band_attempts = [
        out_of_band.try_send(elicitation_request()),
        out_of_band.try_send(elicitation_request()),
    ];
    release_tx.send(()).unwrap();
    holder.await.unwrap();
    dispatch.await.unwrap().unwrap();

    assert!(
        out_of_band_attempts
            .iter()
            .all(|attempt| matches!(attempt, Err(mpsc::error::TrySendError::Full(_)))),
        "dispatch must reserve transport capacity before it claims durable work"
    );
    assert_prompt(
        next_command(&mut command_rx).await,
        "prompt-batched",
        "second turn",
    );
    assert!(matches!(
        next_command(&mut command_rx).await,
        CommandRequest::Cancel { request_id, .. } if request_id == "cancel-batched"
    ));
}

#[tokio::test]
async fn coordinator_drains_events_while_the_acp_command_channel_is_full() {
    let temp = tempfile::tempdir().unwrap();
    let mut durable = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    submit(&mut durable, "prompt-batched", prompt("queued turn"));
    submit(&mut durable, "cancel-batched", RelayCommand::Cancel);
    let relay = Arc::new(RelayCell::new(durable));
    let (event_tx, event_rx) = runtime_event_channel();
    let (wake_tx, wake_rx) = mpsc::channel(1);
    let (command_tx, mut command_rx) = mpsc::channel(2);
    command_tx.try_send(elicitation_request()).unwrap();
    command_tx.try_send(elicitation_request()).unwrap();
    let coordinator = mj_core::runtime::spawn(run_relay_coordinator(
        relay.clone(),
        event_rx,
        wake_rx,
        command_tx,
    ));
    event_tx
        .send(RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    event_tx
        .send(RuntimeEvent::Warning {
            message: "out-of-band channel full".into(),
        })
        .unwrap();
    wait_until(
        || recorded_warning(&relay, "out-of-band channel full"),
        "out-of-band commands stopped the coordinator from draining ACP events",
    )
    .await;

    // Once ACP makes room, the same accepted prompt and cancel still dispatch.
    for _ in 0..2 {
        assert!(matches!(
            next_command(&mut command_rx).await,
            CommandRequest::ResolveElicitation { .. }
        ));
    }
    unix::wake_dispatch(&relay, &wake_tx).unwrap();
    wait_until(
        || command_rx.len() == 2,
        "the coordinator never dispatched the queued commands",
    )
    .await;
    event_tx
        .send(RuntimeEvent::Warning {
            message: "durable channel full".into(),
        })
        .unwrap();
    wait_until(
        || recorded_warning(&relay, "durable channel full"),
        "durable commands stopped the coordinator from draining ACP events",
    )
    .await;
    assert_prompt(
        next_command(&mut command_rx).await,
        "prompt-batched",
        "queued turn",
    );
    assert!(matches!(
        next_command(&mut command_rx).await,
        CommandRequest::Cancel { request_id, .. } if request_id == "cancel-batched"
    ));

    event_tx.send(RuntimeEvent::Stopped).unwrap();
    drop(event_tx);
    drop(wake_tx);
    coordinator.await.unwrap().unwrap();
}

// Hard-won: #987: a withdrawn saved model stranded startup before commands could repair it.
#[tokio::test]
async fn a_selector_hel_applied_for_itself_is_durable_without_a_relay_command() {
    let temp = tempfile::tempdir().unwrap();
    let durable = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    let relay = Arc::new(RelayCell::new(durable));
    let (event_tx, event_rx) = runtime_event_channel();
    let (wake_tx, wake_rx) = mpsc::channel(1);
    let (command_tx, _command_rx) = mpsc::channel(2);
    let coordinator = mj_core::runtime::spawn(run_relay_coordinator(
        relay.clone(),
        event_rx,
        wake_rx,
        command_tx,
    ));

    // Recovering a session whose saved model the harness dropped applies a
    // selector nobody commanded. It must still reach durable state, or the
    // next restart replays the value that stranded the session.
    event_tx
        .send(RuntimeEvent::ConfigApplied {
            request_id: String::new(),
            key: "model".into(),
            value: "recovered".into(),
            config_options: Vec::new(),
        })
        .unwrap();
    tokio::time::timeout(std::time::Duration::from_secs(5), async {
        while relay
            .read(move |relay| {
                relay
                    .operational_state()
                    .config
                    .get("model")
                    .map(String::as_str)
                    != Some("recovered")
            })
            .await
        {
            tokio::time::sleep(std::time::Duration::from_millis(5)).await;
        }
    })
    .await
    .expect("the recovered selector never became durable");

    event_tx.send(RuntimeEvent::Stopped).unwrap();
    drop(event_tx);
    drop(wake_tx);
    coordinator.await.unwrap().unwrap();
}

#[tokio::test]
async fn different_command_types_dispatch_in_acceptance_order() {
    let temp = tempfile::tempdir().unwrap();
    let mut durable = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    submit(
        &mut durable,
        "config-first",
        RelayCommand::SetConfig {
            key: "model".into(),
            value: "before-prompt".into(),
        },
    );
    submit(&mut durable, "prompt-second", prompt("after config"));
    let relay = Arc::new(RelayCell::new(durable));
    let (event_tx, event_rx) = runtime_event_channel();
    let (wake_tx, wake_rx) = mpsc::channel(1);
    let (command_tx, mut command_rx) = mpsc::channel(2);
    let coordinator =
        mj_core::runtime::spawn(run_relay_coordinator(relay, event_rx, wake_rx, command_tx));
    event_tx
        .send(RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();

    assert!(matches!(
        command_rx.recv().await.unwrap(),
        CommandRequest::SetConfig { request_id, .. } if request_id == "config-first"
    ));
    // The prompt waits for the configuration change accepted before it.
    assert!(
        tokio::time::timeout(std::time::Duration::from_millis(25), command_rx.recv())
            .await
            .is_err(),
        "the prompt dispatched before the earlier configuration change finished"
    );
    event_tx
        .send(RuntimeEvent::ConfigApplied {
            request_id: "config-first".into(),
            key: "model".into(),
            value: "before-prompt".into(),
            config_options: Vec::new(),
        })
        .unwrap();
    assert_prompt(
        tokio::time::timeout(std::time::Duration::from_secs(1), command_rx.recv())
            .await
            .unwrap()
            .unwrap(),
        "prompt-second",
        "after config",
    );

    event_tx
        .send(RuntimeEvent::CommandRejected {
            request_id: "prompt-second".into(),
            message: "test shutdown".into(),
            reason: mj_core::event_outcome::OutcomeReason::AdmissionRejected,
        })
        .unwrap();
    event_tx.send(RuntimeEvent::Stopped).unwrap();
    drop(event_tx);
    drop(wake_tx);
    coordinator.await.unwrap().unwrap();
}

#[tokio::test]
async fn rejected_prompt_is_durable_and_does_not_stall_the_queue() {
    let temp = tempfile::tempdir().unwrap();
    let mut durable = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    submit(&mut durable, "prompt-1", prompt("first"));
    submit(&mut durable, "prompt-2", prompt("second"));
    let relay = Arc::new(RelayCell::new(durable));
    let (event_tx, event_rx) = runtime_event_channel();
    let (wake_tx, wake_rx) = mpsc::channel(1);
    let (command_tx, mut command_rx) = mpsc::channel(4);
    let coordinator = mj_core::runtime::spawn(run_relay_coordinator(
        relay.clone(),
        event_rx,
        wake_rx,
        command_tx,
    ));
    event_tx
        .send(RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();

    assert_prompt(command_rx.recv().await.unwrap(), "prompt-1", "first");
    event_tx
        .send(RuntimeEvent::CommandRejected {
            request_id: "prompt-1".into(),
            message: "agent rejected prompt".into(),
            reason: mj_core::event_outcome::OutcomeReason::AdmissionRejected,
        })
        .unwrap();
    assert_prompt(command_rx.recv().await.unwrap(), "prompt-2", "second");
    let observations = relay
        .read(move |relay| relay.events_after(0, RELAY_EVENT_GENESIS_DIGEST).unwrap())
        .await;
    assert!(observations.iter().any(|event| matches!(
        &event.observation,
        RelayObservation::CommandRejected {
            command_id,
            message,
            ..
        }
            if command_id == "prompt-1" && message == "agent rejected prompt"
    )));

    event_tx
        .send(RuntimeEvent::CommandRejected {
            request_id: "prompt-2".into(),
            message: "test shutdown".into(),
            reason: mj_core::event_outcome::OutcomeReason::AdmissionRejected,
        })
        .unwrap();
    drop(event_tx);
    drop(wake_tx);
    coordinator.await.unwrap().unwrap();
}

#[tokio::test]
async fn set_session_mode_waits_for_idle_then_records_a_durable_outcome() {
    let temp = tempfile::tempdir().unwrap();
    let relay = Arc::new(RelayCell::new(
        DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap(),
    ));
    let (event_tx, event_rx) = runtime_event_channel();
    let (wake_tx, wake_rx) = mpsc::channel(1);
    let (command_tx, mut command_rx) = mpsc::channel(4);
    let coordinator = mj_core::runtime::spawn(run_relay_coordinator(
        relay.clone(),
        event_rx,
        wake_rx,
        command_tx,
    ));
    event_tx
        .send(RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();

    relay
        .write(move |relay| submit(relay, "prompt-1", prompt("running")))
        .await;
    wake_coordinator(&wake_tx);
    assert_prompt(command_rx.recv().await.unwrap(), "prompt-1", "running");

    relay
        .write(move |relay| {
            submit(
                relay,
                "session-mode-1",
                RelayCommand::SetSessionMode {
                    mode_id: "plan".into(),
                },
            )
        })
        .await;
    wake_coordinator(&wake_tx);
    assert!(
        tokio::time::timeout(std::time::Duration::from_millis(25), command_rx.recv())
            .await
            .is_err(),
        "the session mode dispatched before the active prompt finished"
    );

    event_tx
        .send(RuntimeEvent::PromptFinished {
            diagnostic: None,
            request_id: "prompt-1".into(),
            stop_reason: "end_turn".into(),
            usage: None,
        })
        .unwrap();
    assert!(matches!(
        tokio::time::timeout(std::time::Duration::from_secs(1), command_rx.recv())
            .await
            .unwrap()
            .unwrap(),
        CommandRequest::SetSessionMode { request_id, mode_id }
            if request_id == "session-mode-1" && mode_id == "plan"
    ));
    event_tx
        .send(RuntimeEvent::SessionModeApplied {
            request_id: "session-mode-1".into(),
            mode_id: "plan".into(),
            config_options: Vec::new(),
            modes: None,
        })
        .unwrap();
    wait_for_relay_state(&relay, |state| {
        state.config.get("mode").map(String::as_str) == Some("plan")
    })
    .await;

    event_tx.send(RuntimeEvent::Stopped).unwrap();
    drop(event_tx);
    drop(wake_tx);
    coordinator.await.unwrap().unwrap();
}

#[tokio::test(start_paused = true)]
async fn a_rejected_session_mode_change_reports_the_failure_and_leaves_the_mode_alone() {
    let temp = tempfile::tempdir().unwrap();
    let relay = Arc::new(RelayCell::new(
        DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap(),
    ));
    let (event_tx, event_rx) = runtime_event_channel();
    let (wake_tx, wake_rx) = mpsc::channel(1);
    let (command_tx, mut command_rx) = mpsc::channel(4);
    let coordinator = mj_core::runtime::spawn(run_relay_coordinator(
        relay.clone(),
        event_rx,
        wake_rx,
        command_tx,
    ));
    event_tx
        .send(RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();

    relay
        .write(move |relay| {
            submit(
                relay,
                "session-mode-1",
                RelayCommand::SetSessionMode {
                    mode_id: "plan".into(),
                },
            )
        })
        .await;
    wake_coordinator(&wake_tx);
    assert!(matches!(
        command_rx.recv().await.unwrap(),
        CommandRequest::SetSessionMode { request_id, mode_id }
            if request_id == "session-mode-1" && mode_id == "plan"
    ));
    event_tx
        .send(RuntimeEvent::CommandRejected {
            request_id: "session-mode-1".into(),
            message: "set session mode to plan: no such mode".into(),
            reason: mj_core::event_outcome::OutcomeReason::AdmissionRejected,
        })
        .unwrap();
    wait_for_relay_state(&relay, |state| !state.config.contains_key("mode")).await;

    event_tx.send(RuntimeEvent::Stopped).unwrap();
    drop(event_tx);
    drop(wake_tx);
    coordinator.await.unwrap().unwrap();
}

// Wait for the event: the serialized writer and durable SQLite commit have no time bound.
#[tokio::test]
async fn execution_mode_restoration_waits_for_idle_and_records_the_confirmed_mode() {
    let request = RelayRequest::Submit {
        command_id: "restore-mode".into(),
        command: RelayCommand::RestoreExecutionMode,
    };
    assert!(!request.supported_at(27));
    assert!(request.supported_at(RELAY_PROTOCOL_VERSION));

    let temp = tempfile::tempdir().unwrap();
    let relay = Arc::new(RelayCell::new(
        DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap(),
    ));
    let (event_tx, event_rx) = runtime_event_channel();
    let (wake_tx, wake_rx) = mpsc::channel(1);
    let (command_tx, mut command_rx) = mpsc::channel(4);
    let mut coordinator = mj_core::runtime::spawn(run_relay_coordinator(
        relay.clone(),
        event_rx,
        wake_rx,
        command_tx,
    ));
    event_tx
        .send(RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    relay
        .write(move |relay| submit(relay, "prompt-1", prompt("running")))
        .await;
    wake_coordinator(&wake_tx);
    assert_prompt(command_rx.recv().await.unwrap(), "prompt-1", "running");
    relay
        .write(move |relay| submit(relay, "restore-mode", RelayCommand::RestoreExecutionMode))
        .await;
    wake_coordinator(&wake_tx);
    assert!(
        tokio::time::timeout(std::time::Duration::from_millis(25), command_rx.recv())
            .await
            .is_err()
    );
    event_tx
        .send(RuntimeEvent::PromptFinished {
            diagnostic: None,
            request_id: "prompt-1".into(),
            stop_reason: "end_turn".into(),
            usage: None,
        })
        .unwrap();
    let observed = tokio::select! {
        command = command_rx.recv() => command,
        result = &mut coordinator => panic!("relay coordinator exited before restoring execution mode: {result:?}"),
    };
    assert!(
        matches!(observed, Some(CommandRequest::RestoreExecutionMode { request_id }) if request_id == "restore-mode")
    );
    event_tx
        .send(RuntimeEvent::ConfigApplied {
            request_id: "restore-mode".into(),
            key: "mode".into(),
            value: "auto".into(),
            config_options: Vec::new(),
        })
        .unwrap();
    wait_for_relay_state(&relay, |state| {
        state.config.get("mode").map(String::as_str) == Some("auto")
    })
    .await;
    let events = relay
        .read(move |relay| relay.events_after(0, RELAY_EVENT_GENESIS_DIGEST).unwrap())
        .await;
    assert!(events.iter().any(|event| matches!(&event.observation,
        RelayObservation::CommandCompleted { command_id, outcome: mj_core::relay::RelayCommandOutcome::Configured, .. }
            if command_id == "restore-mode"
    )));
    event_tx.send(RuntimeEvent::Stopped).unwrap();
    drop(event_tx);
    drop(wake_tx);
    coordinator.await.unwrap().unwrap();
    drop(relay);
    let reopened = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    assert_eq!(
        reopened
            .operational_state()
            .config
            .get("mode")
            .map(String::as_str),
        Some("auto")
    );
}

#[tokio::test(start_paused = true)]
async fn config_cancel_and_close_commands_have_durable_terminal_outcomes() {
    let temp = tempfile::tempdir().unwrap();
    let relay = Arc::new(RelayCell::new(
        DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap(),
    ));
    let (event_tx, event_rx) = runtime_event_channel();
    let (wake_tx, wake_rx) = mpsc::channel(1);
    let (command_tx, mut command_rx) = mpsc::channel(4);
    let coordinator = mj_core::runtime::spawn(run_relay_coordinator(
        relay.clone(),
        event_rx,
        wake_rx,
        command_tx,
    ));
    event_tx
        .send(RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();

    relay
        .write(move |relay| {
            submit(
                relay,
                "config-1",
                RelayCommand::SetConfig {
                    key: "model".into(),
                    value: "test-model".into(),
                },
            )
        })
        .await;
    wake_coordinator(&wake_tx);
    assert!(matches!(
        command_rx.recv().await.unwrap(),
        CommandRequest::SetConfig { request_id, key, value }
            if request_id == "config-1" && key == "model" && value == "test-model"
    ));
    event_tx
        .send(RuntimeEvent::ConfigApplied {
            request_id: "config-1".into(),
            key: "model".into(),
            value: "test-model".into(),
            config_options: Vec::new(),
        })
        .unwrap();
    wait_for_relay_state(&relay, |state| {
        state.config.get("model").map(String::as_str) == Some("test-model")
    })
    .await;

    relay
        .write(move |relay| submit(relay, "prompt-1", prompt("running")))
        .await;
    wake_coordinator(&wake_tx);
    assert_prompt(command_rx.recv().await.unwrap(), "prompt-1", "running");
    relay
        .write(move |relay| submit(relay, "cancel-1", RelayCommand::Cancel))
        .await;
    unix::wake_dispatch(&relay, &wake_tx).unwrap();
    assert!(matches!(
        command_rx.recv().await.unwrap(),
        CommandRequest::Cancel { request_id, .. } if request_id == "cancel-1"
    ));
    event_tx
        .send(RuntimeEvent::CancelApplied {
            request_id: "cancel-1".into(),
        })
        .unwrap();
    event_tx
        .send(RuntimeEvent::PromptFinished {
            diagnostic: None,
            request_id: "prompt-1".into(),
            stop_reason: "cancelled".into(),
            usage: None,
        })
        .unwrap();
    wait_for_relay_state(&relay, |state| {
        state.execution == RelayExecutionState::Idle && state.active_prompt.is_none()
    })
    .await;

    relay
        .write(move |relay| {
            submit(
                relay,
                "barrier-before-close",
                RelayCommand::BeginCheckpoint {
                    reason: Some("close test".into()),
                    preserves_uncertain_steering: false,
                },
            )
        })
        .await;
    wake_coordinator(&wake_tx);
    wait_for_relay_state(&relay, |state| state.checkpoint_ready.is_some()).await;
    let expected = relay
        .read(move |relay| relay.operational_state().checkpoint_ready.unwrap())
        .await;
    relay
        .write(move |relay| {
            submit(
                relay,
                "close-01",
                RelayCommand::Close {
                    barrier_command_id: "barrier-before-close".into(),
                    expected,
                },
            )
        })
        .await;
    relay
        .write(move |relay| {
            submit(
                relay,
                "complete-before-close",
                RelayCommand::CompleteCheckpoint {
                    barrier_command_id: "barrier-before-close".into(),
                },
            )
        })
        .await;
    wake_coordinator(&wake_tx);
    assert!(matches!(
        command_rx.recv().await.unwrap(),
        CommandRequest::Close { request_id } if request_id == "close-01"
    ));
    event_tx
        .send(RuntimeEvent::CloseApplied {
            request_id: "close-01".into(),
        })
        .unwrap();
    wait_for_relay_state(&relay, |state| {
        state.execution == RelayExecutionState::Closed
    })
    .await;

    event_tx.send(RuntimeEvent::Stopped).unwrap();
    drop(event_tx);
    drop(wake_tx);
    coordinator.await.unwrap().unwrap();
    let observations = relay
        .read(move |relay| relay.events_after(0, RELAY_EVENT_GENESIS_DIGEST).unwrap())
        .await;
    assert!(observations.iter().any(|event| matches!(
        &event.observation,
        RelayObservation::CommandCompleted {
            command_id,
            outcome: mj_core::relay::RelayCommandOutcome::Cancelled,
         ..} if command_id == "cancel-1"
    )));
    assert!(
        observations
            .iter()
            .any(|event| matches!(&event.observation, RelayObservation::Closed))
    );
}

fn wake_coordinator(wake_tx: &mpsc::Sender<()>) {
    match wake_tx.try_send(()) {
        Ok(()) | Err(mpsc::error::TrySendError::Full(())) => {}
        Err(error) => panic!("coordinator wake channel closed: {error}"),
    }
}

async fn wait_for_relay_state(
    relay: &Arc<RelayCell>,
    predicate: impl Fn(&mj_core::relay::RelayOperationalState) -> bool,
) {
    wait_for("relay state to reach the expected condition", async {
        loop {
            if predicate(&relay.read(move |relay| relay.operational_state()).await) {
                break;
            }
            tokio::task::yield_now().await;
        }
    })
    .await;
}

#[test]
fn typed_acp_observations_are_journaled() {
    let temp = tempfile::tempdir().unwrap();
    let relay = Arc::new(RelayCell::new(
        DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap(),
    ));
    let mut in_flight = BTreeMap::new();
    unix::record_runtime_event(
        &relay,
        &mut in_flight,
        RuntimeEvent::Connected {
            agent_name: Some("test-agent".into()),
            agent_version: Some("1".into()),
            protocol_version: Some(ProtocolVersion::V1),
            capabilities: Some(Box::new(AgentCapabilities::default())),
            agent_info: Some(Implementation::new("test-agent", "1")),
            steering_supported: Some(true),
        },
    )
    .unwrap();
    let update = SessionUpdate::AgentMessageChunk(
        ContentChunk::new(ContentBlock::Text(TextContent::new("hello"))).message_id("message-1"),
    );
    unix::record_runtime_event(
        &relay,
        &mut in_flight,
        RuntimeEvent::SessionUpdate {
            update: serde_json::to_value(update).unwrap(),
        },
    )
    .unwrap();

    relay.write_blocking(move |relay| relay.flush_for_clean_shutdown().unwrap());
    let events = relay
        .read_blocking(move |relay| relay.events_after(0, RELAY_EVENT_GENESIS_DIGEST).unwrap());
    assert!(
        events
            .iter()
            .any(|event| matches!(event.observation, RelayObservation::AgentInitialized { .. }))
    );
    assert!(
        events
            .iter()
            .any(|event| matches!(event.observation, RelayObservation::SessionUpdate { .. }))
    );
    assert_eq!(
        relay.read_blocking(move |relay| relay.operational_state().steering_supported),
        Some(true)
    );
    relay.write_blocking(move |relay| relay.clear_acp_readiness());
    assert_eq!(
        relay.read_blocking(move |relay| relay.operational_state().steering_supported),
        None
    );
    drop(relay);
    let reopened = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    assert_eq!(reopened.operational_state().steering_supported, None);
}

// Hard-won: BrokkAi/muse-acp#382: Muse advertised only `steering.supported`,
// so its queued prompts waited for the turn to end.
#[test]
fn advertised_steering_enables_automatic_steering() {
    let temp = tempfile::tempdir().unwrap();
    let relay = Arc::new(RelayCell::new(
        DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap(),
    ));
    let mut in_flight = BTreeMap::new();
    unix::record_runtime_event(
        &relay,
        &mut in_flight,
        RuntimeEvent::Connected {
            agent_name: Some("test-agent".into()),
            agent_version: Some("1".into()),
            protocol_version: Some(ProtocolVersion::V1),
            capabilities: Some(Box::new(AgentCapabilities::default())),
            agent_info: Some(Implementation::new("test-agent", "1")),
            steering_supported: Some(true),
        },
    )
    .unwrap();

    relay.write_blocking(move |relay| {
        submit(relay, "prompt-first", prompt("first"));
        assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
        submit(relay, "prompt-second", prompt("second"));
        let claimed = relay.claim_pending_commands(true).unwrap();
        let [steer] = claimed.as_slice() else {
            panic!("a steering bridge must auto-steer the queued prompt: {claimed:?}");
        };
        assert!(steer.command_id.starts_with("auto-steer-"));
        assert!(matches!(
            &steer.command,
            RelayCommand::Steer { queued_prompt_id, .. } if queued_prompt_id == "prompt-second"
        ));
    });
}

// Hard-won: d2f26b4c6: recovery started before the bridge restart reached the transcript.
#[test]
fn harness_restarting_interrupts_in_flight_commands() {
    for control in ["none", "cancel", "steer"] {
        let temp = tempfile::tempdir().unwrap();
        let mut durable = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
        durable
            .record_observation(RelayObservation::SessionConfigured {
                config_options: Vec::new(),
            })
            .unwrap();
        durable.set_steering_delivery_mode(mj_core::config::HarnessKind::Dsh, false);
        submit(&mut durable, "prompt-1", prompt("go"));
        let mut in_flight = BTreeMap::new();
        for claimed in durable.claim_pending_commands(true).unwrap() {
            in_flight.insert(claimed.command_id, claimed.command);
        }
        match control {
            "cancel" => submit(
                &mut durable,
                "cancel-command",
                RelayCommand::CancelTurnFor {
                    active_prompt_id: "prompt-1".into(),
                },
            ),
            "steer" => {
                submit(&mut durable, "queued-input", prompt("new input"));
                submit(
                    &mut durable,
                    "steer-command",
                    RelayCommand::Steer {
                        active_prompt_id: "prompt-1".into(),
                        queued_prompt_id: "queued-input".into(),
                    },
                );
            }
            _ => submit(
                &mut durable,
                "queued-checkpoint",
                RelayCommand::BeginCheckpoint {
                    reason: Some("wait for the current turn".into()),
                    preserves_uncertain_steering: false,
                },
            ),
        }
        for claimed in durable.claim_pending_commands(true).unwrap() {
            in_flight.insert(claimed.command_id, claimed.command);
        }
        let relay = Arc::new(RelayCell::new(durable));
        unix::record_runtime_event(
            &relay,
            &mut in_flight,
            RuntimeEvent::HarnessRestarting {
                reload: None,
                message: "ACP bridge exited; reloading the native session".into(),
            },
        )
        .unwrap();
        assert!(in_flight.is_empty());
        let (events, no_pending) = relay.write_blocking(move |durable| {
            (
                durable.events_after(0, RELAY_EVENT_GENESIS_DIGEST).unwrap(),
                durable.claim_pending_commands(false).unwrap().is_empty(),
            )
        });
        let interrupted = events
            .iter()
            .position(|event| {
                matches!(
                    &event.observation, RelayObservation::CommandInterrupted { command_id, .. }
                        if command_id == "prompt-1"
                )
            })
            .unwrap();
        let restarted = events
            .iter()
            .position(|event| matches!(event.observation, RelayObservation::SessionRestarted))
            .unwrap();
        assert!(interrupted < restarted);
        assert!(!events.iter().any(
            |event| matches!(&event.observation, RelayObservation::CommandStarted { command_id, .. }
            if mj_core::continuation::is_restart_continuation(command_id))
        ));
        assert!(no_pending);
        unix::record_runtime_event(
            &relay,
            &mut in_flight,
            RuntimeEvent::SessionConfigured {
                config_options: Vec::new(),
            },
        )
        .unwrap();
        relay.write_blocking(move |durable| {
            let claimed = durable.claim_pending_commands(true).unwrap();
            if control == "cancel" {
                assert!(
                    claimed.is_empty(),
                    "a pending cancel must survive restart ordering"
                );
            } else {
                assert_eq!(claimed.len(), 1);
                assert!(claimed[0].command_id.starts_with("auto-continue-restart-"));
                let mut projection = mj_core::state::MaterializedSession::empty(SESSION_ID);
                for event in durable.events_after(0, RELAY_EVENT_GENESIS_DIGEST).unwrap() {
                    let projected =
                        mj_transcript::projection::project_relay_event(&projection, &event)
                            .unwrap();
                    mj_transcript::projection::apply_committed_projection_event(
                        &mut projection,
                        &event,
                        projected.mutation,
                    )
                    .unwrap();
                }
                assert_eq!(
                    projection.active_turn.as_ref().unwrap().command_id,
                    claimed[0].command_id
                );
                assert!(matches!(
                    projection.execution,
                    mj_core::state::MaterializedExecutionState::Running { .. }
                ));
                if control == "steer" {
                    let state = durable.operational_state();
                    assert_eq!(state.queued_prompts[0].command_id, "queued-input");
                    assert_eq!(
                        state.steering.unwrap().status,
                        mj_core::relay::SteeringStatus::Unconfirmed
                    );
                }
            }
        });
    }
}

#[test]
fn harness_restarting_retires_dead_questions_before_a_live_cut() {
    let temp = tempfile::tempdir().unwrap();
    let mut durable = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    submit(&mut durable, "prompt-1", prompt("go"));
    let relay = Arc::new(RelayCell::new(durable));
    let mut in_flight = BTreeMap::new();
    in_flight.insert("prompt-1".into(), prompt("go"));

    // Hard-won: d9dcf7c: interruption exposed a cut with a dead question responder.
    let question = mj_core::elicitation::ElicitationRequest::from_acp_params("dead-responder", serde_json::json!({
        "mode":"form", "sessionId":SESSION_ID, "message":"Approve?", "requestedSchema":{"type":"object","properties":{}}
    })).unwrap();
    relay.write_blocking(move |owner| {
        owner.claim_pending_commands(true).unwrap();
        owner
            .record_observation(RelayObservation::ElicitationRequested { request: question })
            .unwrap();
    });
    let mut cut = relay.write_blocking(move |relay| relay.reserve_live_baseline());
    assert!(cut.try_recv().is_err());
    unix::record_runtime_event(
        &relay,
        &mut in_flight,
        RuntimeEvent::HarnessRestarting {
            reload: None,
            message: "ACP bridge exited; reloading the native session".into(),
        },
    )
    .unwrap();

    assert!(
        in_flight.is_empty(),
        "the in-flight prompt must be interrupted"
    );
    let events = relay
        .read_blocking(move |relay| relay.events_after(0, RELAY_EVENT_GENESIS_DIGEST).unwrap());
    assert!(events.iter().any(|event| matches!(
        &event.observation,
        RelayObservation::Warning { message } if message.contains("reloading the native session")
    )));
    assert!(events.iter().any(|event| matches!(
        &event.observation,
        RelayObservation::CommandInterrupted { command_id, .. } if command_id == "prompt-1"
    )));
    let interrupted = events
        .iter()
        .position(|event| {
            matches!(
                event.observation,
                RelayObservation::CommandInterrupted { .. }
            )
        })
        .unwrap();
    let restarted = events
        .iter()
        .position(|event| matches!(event.observation, RelayObservation::SessionRestarted))
        .unwrap();
    assert!(interrupted < restarted);
    let cut = cut.try_recv().unwrap().unwrap();
    assert!(cut.questions.is_empty());
    assert!(cut.state.open_request.is_none());
}

// Hard-won: de056ae: late TerminalStarted reopened a completed fallback card and blocked recovery.
#[test]
fn terminal_lifecycle_journals_a_fallback_tool_and_tail_capped_output() {
    let temp = tempfile::tempdir().unwrap();
    let relay = Arc::new(RelayCell::new(
        DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap(),
    ));
    let mut in_flight = BTreeMap::new();

    let ordinal_before_start =
        relay.read_blocking(move |relay| relay.operational_state().latest_ordinal);
    unix::record_runtime_event(
        &relay,
        &mut in_flight,
        RuntimeEvent::TerminalStarted {
            terminal_id: "term-1".into(),
            command: "cargo test".into(),
            started_at_ms: 1_000,
        },
    )
    .unwrap();
    let operational = relay.read_blocking(move |relay| relay.operational_state());
    assert_eq!(operational.latest_ordinal, ordinal_before_start + 1);
    assert_eq!(
        operational.active_agent_terminals,
        [mj_core::relay::ActiveAgentTerminal {
            terminal_id: "term-1".into(),
            command: "cargo test".into(),
            started_at_ms: 1_000,
        }],
        "starting a terminal remains visible operationally"
    );
    let started_events = relay
        .read_blocking(move |relay| relay.events_after(0, RELAY_EVENT_GENESIS_DIGEST).unwrap());
    assert!(started_events.iter().any(|event| matches!(
        &event.observation,
        RelayObservation::SessionUpdate { update }
            if matches!(update.as_ref(), SessionUpdate::ToolCall(call)
                if crate::acp::is_fallback_terminal_tool_call(call)
                    && call.title == "cargo test")
    )));

    // A build log the size of a real one: far past both the pipe buffer and
    // the journal cap, so only the tail can survive.
    let mut output = String::from("first line of the build log\n");
    while output.len() < 512 * 1024 {
        output.push_str("compiling something that says nothing useful\n");
    }
    output.push_str("error: the last line is the one that matters\n");
    let produced = output.len();

    let mut cut = relay.write_blocking(move |relay| relay.reserve_live_baseline());
    assert!(cut.try_recv().is_err());
    unix::record_runtime_event(
        &relay,
        &mut in_flight,
        RuntimeEvent::TerminalClosed {
            terminal_id: "term-1".into(),
            output,
            truncated: false,
            exit_code: Some(101),
            signal: None,
        },
    )
    .unwrap();

    let cut = cut.try_recv().unwrap().unwrap();
    let completed_frontier = relay.read_blocking(move |relay| relay.latest_ordinal());
    assert_eq!(cut.state.latest_ordinal, completed_frontier);
    unix::record_runtime_event(
        &relay,
        &mut in_flight,
        RuntimeEvent::TerminalStarted {
            terminal_id: "term-1".into(),
            command: "cargo test".into(),
            started_at_ms: 1_000,
        },
    )
    .unwrap();
    assert_eq!(
        relay.read_blocking(move |relay| relay.latest_ordinal()),
        completed_frontier
    );
    assert!(relay.read_blocking(move |relay| relay.tools_in_flight().is_empty()));
    assert!(
        relay.read_blocking(move |relay| relay
            .operational_state()
            .active_agent_terminals
            .is_empty()),
        "the provisional activity disappears as soon as the child exits"
    );

    let events = relay
        .read_blocking(move |relay| relay.events_after(0, RELAY_EVENT_GENESIS_DIGEST).unwrap());
    let event = events
        .iter()
        .find(|event| matches!(event.observation, RelayObservation::TerminalOutput { .. }))
        .expect("the closed terminal is journaled");
    let RelayObservation::TerminalOutput {
        terminal_id,
        output,
        truncated,
        exit_code,
        signal,
    } = &event.observation
    else {
        unreachable!("matched a terminal observation above");
    };

    assert_eq!(terminal_id, "term-1");
    assert_eq!(*exit_code, Some(101));
    assert_eq!(*signal, None);
    assert!(*truncated, "dropping the head must be disclosed");
    assert!(
        output.ends_with("error: the last line is the one that matters\n"),
        "the tail of the output is what says how the command ended"
    );
    assert!(
        !output.contains("first line of the build log"),
        "the head is what gets dropped, not the tail"
    );
    assert!(output.contains("[mj dropped"), "the drop is disclosed");
    assert!(
        output.len() < produced,
        "the journal copy is capped below what the terminal produced"
    );
    assert!(
        serde_json::to_vec(event).unwrap().len() <= mj_core::relay::RELAY_EVENT_BYTE_BUDGET,
        "the capped event fits a replay page without further clamping"
    );
}

#[test]
fn a_fast_terminal_cannot_be_resurrected_by_a_late_start_event() {
    let temp = tempfile::tempdir().unwrap();
    let relay = Arc::new(RelayCell::new(
        DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap(),
    ));
    let mut in_flight = BTreeMap::new();

    unix::record_runtime_event(
        &relay,
        &mut in_flight,
        RuntimeEvent::TerminalClosed {
            terminal_id: "term-1".into(),
            output: String::new(),
            truncated: false,
            exit_code: Some(0),
            signal: None,
        },
    )
    .unwrap();
    unix::record_runtime_event(
        &relay,
        &mut in_flight,
        RuntimeEvent::TerminalStarted {
            terminal_id: "term-1".into(),
            command: "true".into(),
            started_at_ms: 1_000,
        },
    )
    .unwrap();

    assert!(
        relay.read_blocking(move |relay| relay
            .operational_state()
            .active_agent_terminals
            .is_empty())
    );
}

fn agent_output(text: &str, message_id: &str) -> RuntimeEvent {
    RuntimeEvent::SessionUpdate {
        update: serde_json::to_value(SessionUpdate::AgentMessageChunk(
            ContentChunk::new(ContentBlock::Text(TextContent::new(text))).message_id(message_id),
        ))
        .unwrap(),
    }
}

/// The raw SDK result forwarded by the Claude adapter at a model boundary.
fn claude_result(origin: &str) -> mj_core::acp::ClaudeTurnResult {
    mj_core::acp::ClaudeTurnResult::from_sdk_message(&serde_json::json!({
        "type": "result", "subtype": "success", "is_error": false, "num_turns": 2,
        "stop_reason": "end_turn", "result": "done",
        "usage": {"input_tokens": 100, "output_tokens": 7},
        "origin": {"kind": origin},
    }))
    .unwrap()
    .unwrap()
}

fn harness_turn_open(relay: &Arc<RelayCell>) -> bool {
    relay.read_blocking(move |relay| relay.operational_state().harness_turn.is_some())
}

/// Claude Code re-invokes itself when a background task it started finishes.
/// The coordinator keeps a prompt typed during that turn in mj's queue until
/// the turn boundary, while a checkpoint barrier waits on the same turn state.
#[tokio::test]
async fn a_self_started_turn_holds_prompt_promotion_and_checkpoint_admission() {
    let temp = tempfile::tempdir().unwrap();
    let mut durable = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    durable.set_harness_turn_policy(crate::relay::HarnessTurnPolicy::ClaudeAdapter);
    let relay = Arc::new(RelayCell::new(durable));
    let (event_tx, event_rx) = runtime_event_channel();
    let (wake_tx, wake_rx) = mpsc::channel(1);
    let (command_tx, mut command_rx) = mpsc::channel(4);
    let coordinator = mj_core::runtime::spawn(run_relay_coordinator(
        relay.clone(),
        event_rx,
        wake_rx,
        command_tx,
    ));
    event_tx
        .send(RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();

    // Agent output with no prompt in flight: the harness picked its work back
    // up on its own.
    event_tx
        .send(agent_output("the tests passed", "resumed-1"))
        .unwrap();
    wait_until(
        || harness_turn_open(&relay),
        "agent output at idle did not open a turn",
    )
    .await;
    assert_eq!(
        relay
            .read(move |relay| relay.operational_state().execution)
            .await,
        RelayExecutionState::Running
    );

    // A prompt typed during that turn stays in the durable queue; it never
    // enters the adapter's queue, which cancellation may discard.
    relay
        .write(move |relay| submit(relay, "prompt-mid-turn", prompt("also look at this")))
        .await;
    wake_coordinator(&wake_tx);
    wait_until_async(
        || async {
            let state = relay.read(move |relay| relay.operational_state()).await;
            state.harness_turn.is_some()
                && state.active_prompt.is_none()
                && state
                    .queued_prompts
                    .iter()
                    .any(|queued| queued.command_id == "prompt-mid-turn")
        },
        "the prompt did not remain queued during the harness turn",
    )
    .await;
    assert!(
        command_rx.try_recv().is_err(),
        "the adapter must not receive a prompt during the harness turn"
    );

    // A turn-end marker settles the autonomous cycle, then promotion sends the
    // queued prompt exactly once.
    event_tx
        .send(RuntimeEvent::ClaudeTurnResult(claude_result(
            "task-notification",
        )))
        .unwrap();
    assert_prompt(
        next_command(&mut command_rx).await,
        "prompt-mid-turn",
        "also look at this",
    );
    wait_until(
        || !harness_turn_open(&relay),
        "the cycle result did not settle the harness turn",
    )
    .await;

    event_tx
        .send(RuntimeEvent::PromptFinished {
            diagnostic: None,
            request_id: "prompt-mid-turn".into(),
            stop_reason: "end_turn".into(),
            usage: None,
        })
        .unwrap();
    wait_until_async(
        || async {
            relay
                .read(move |relay| relay.operational_state().active_prompt.is_none())
                .await
        },
        "the queued prompt did not finish",
    )
    .await;
    event_tx
        .send(agent_output("and now the second task", "resumed-2"))
        .unwrap();
    wait_until(
        || harness_turn_open(&relay),
        "the second cycle did not open a turn",
    )
    .await;

    // A checkpoint barrier waits for that turn instead of cutting through it.
    relay
        .write(move |relay| {
            submit(
                relay,
                "barrier-mid-turn",
                RelayCommand::BeginCheckpoint {
                    reason: Some("recovery copy".into()),
                    preserves_uncertain_steering: false,
                },
            )
        })
        .await;
    wake_coordinator(&wake_tx);
    // Long enough for the coordinator to run a claim cycle on that wake, so a
    // barrier it would have admitted is admitted before this assertion.
    tokio::time::sleep(std::time::Duration::from_millis(50)).await;
    assert!(
        relay
            .read(move |relay| relay.operational_state().checkpoint_barrier.is_none())
            .await,
        "a checkpoint barrier was admitted while the harness was working"
    );

    event_tx
        .send(RuntimeEvent::ClaudeTurnResult(claude_result(
            "task-notification",
        )))
        .unwrap();
    wait_until_async(
        || async {
            relay
                .read(move |relay| {
                    relay.operational_state().checkpoint_barrier.as_deref()
                        == Some("barrier-mid-turn")
                })
                .await
        },
        "the checkpoint barrier was not admitted once the harness turn settled",
    )
    .await;
    let state = relay.read(move |relay| relay.operational_state()).await;
    assert!(state.harness_turn.is_none());
    assert_eq!(state.execution, RelayExecutionState::Idle);
    assert!(state.last_harness_turn_started_ordinal.is_some());

    drop(event_tx);
    drop(wake_tx);
    coordinator.await.unwrap().unwrap();
}

/// A bridge replacement settles the old harness turn, but the queued prompt
/// waits until the replacement session is configured before it is sent.
// Hard-won: #1225: a bridge restart could leave a prompt held by a turn that no longer existed.
#[tokio::test]
async fn a_bridge_restart_releases_a_held_prompt_after_session_readiness() {
    let temp = tempfile::tempdir().unwrap();
    let mut durable = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    durable.set_harness_turn_policy(crate::relay::HarnessTurnPolicy::ClaudeAdapter);
    let relay = Arc::new(RelayCell::new(durable));
    let (event_tx, event_rx) = runtime_event_channel();
    let (wake_tx, wake_rx) = mpsc::channel(1);
    let (command_tx, mut command_rx) = mpsc::channel(4);
    let coordinator = mj_core::runtime::spawn(run_relay_coordinator(
        relay.clone(),
        event_rx,
        wake_rx,
        command_tx,
    ));
    event_tx
        .send(RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    event_tx
        .send(agent_output("working through a task", "restart-turn"))
        .unwrap();
    wait_until(
        || harness_turn_open(&relay),
        "agent output did not open a harness turn",
    )
    .await;

    relay
        .write(move |relay| {
            submit(
                relay,
                "prompt-after-restart",
                prompt("continue after restart"),
            )
        })
        .await;
    wake_coordinator(&wake_tx);
    wait_until_async(
        || async {
            relay
                .read(move |relay| relay.operational_state().queued_prompts.len() == 1)
                .await
        },
        "the prompt was not accepted into the relay queue",
    )
    .await;
    assert!(command_rx.try_recv().is_err());

    event_tx
        .send(RuntimeEvent::HarnessRestarting {
            reload: None,
            message: "test bridge restart".into(),
        })
        .unwrap();
    wait_until_async(
        || async {
            let state = relay.read(move |relay| relay.operational_state()).await;
            state.harness_turn.is_none() && state.acp_ready == Some(false)
        },
        "bridge restart did not close the old turn and readiness",
    )
    .await;
    assert!(
        command_rx.try_recv().is_err(),
        "a held prompt must wait while the replacement bridge is opening"
    );

    event_tx
        .send(RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    assert_prompt(
        next_command(&mut command_rx).await,
        "prompt-after-restart",
        "continue after restart",
    );
    tokio::task::yield_now().await;
    assert!(command_rx.try_recv().is_err());

    event_tx.send(RuntimeEvent::Stopped).unwrap();
    drop(event_tx);
    drop(wake_tx);
    coordinator.await.unwrap().unwrap();
}

/// A stopped harness exits its worker; recovery closes the old turn and sends
/// the durable prompt only after the replacement worker configures ACP.
// Hard-won: #1225: a harness exit could otherwise leave a queued prompt held by a dead turn.
#[tokio::test]
async fn harness_exit_during_a_turn_releases_held_prompt_after_worker_recovery() {
    let temp = tempfile::tempdir().unwrap();
    let mut durable = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    durable.set_harness_turn_policy(crate::relay::HarnessTurnPolicy::ClaudeAdapter);
    let relay = Arc::new(RelayCell::new(durable));
    let (event_tx, event_rx) = runtime_event_channel();
    let (wake_tx, wake_rx) = mpsc::channel(1);
    let (command_tx, mut command_rx) = mpsc::channel(4);
    let coordinator = mj_core::runtime::spawn(run_relay_coordinator(
        relay.clone(),
        event_rx,
        wake_rx,
        command_tx,
    ));
    event_tx
        .send(RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    event_tx
        .send(agent_output("working through a task", "exit-turn"))
        .unwrap();
    wait_until(
        || harness_turn_open(&relay),
        "agent output did not open a harness turn",
    )
    .await;

    relay
        .write(move |relay| {
            submit(
                relay,
                "prompt-after-exit",
                prompt("continue after harness exit"),
            )
        })
        .await;
    wake_coordinator(&wake_tx);
    wait_until_async(
        || async {
            relay
                .read(move |relay| {
                    relay
                        .operational_state()
                        .queued_prompts
                        .iter()
                        .any(|queued| queued.command_id == "prompt-after-exit")
                })
                .await
        },
        "the prompt did not stay in the durable queue",
    )
    .await;
    assert!(command_rx.try_recv().is_err());

    event_tx.send(RuntimeEvent::Stopped).unwrap();
    coordinator.await.unwrap().unwrap();
    assert!(
        harness_turn_open(&relay),
        "Stopped leaves recovery to close the turn"
    );
    drop(relay);

    let mut recovered = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    recovered.set_harness_turn_policy(crate::relay::HarnessTurnPolicy::ClaudeAdapter);
    recovered
        .record_observation(RelayObservation::SessionRestarted)
        .unwrap();
    let relay = Arc::new(RelayCell::new(recovered));
    let (event_tx, event_rx) = runtime_event_channel();
    let (wake_tx, wake_rx) = mpsc::channel(1);
    let (command_tx, mut command_rx) = mpsc::channel(4);
    let coordinator = mj_core::runtime::spawn(run_relay_coordinator(
        relay.clone(),
        event_rx,
        wake_rx,
        command_tx,
    ));
    event_tx
        .send(RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    assert_prompt(
        next_command(&mut command_rx).await,
        "prompt-after-exit",
        "continue after harness exit",
    );
    tokio::task::yield_now().await;
    assert!(command_rx.try_recv().is_err());

    event_tx.send(RuntimeEvent::Stopped).unwrap();
    drop(event_tx);
    drop(wake_tx);
    coordinator.await.unwrap().unwrap();
}

/// Esc's exact cancellation interrupts a Claude cycle with no active
/// prompt; the queued user prompt starts once that cycle reports its result.
// Hard-won: #1225: adapter cancellation could discard a prompt Hel had already shown as active.
#[tokio::test]
async fn cancel_turn_during_a_claude_harness_turn_dispatches_queued_prompt_once() {
    let temp = tempfile::tempdir().unwrap();
    let mut durable = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    durable.set_harness_turn_policy(crate::relay::HarnessTurnPolicy::ClaudeAdapter);
    let relay = Arc::new(RelayCell::new(durable));
    let (event_tx, event_rx) = runtime_event_channel();
    let (wake_tx, wake_rx) = mpsc::channel(1);
    let (command_tx, mut command_rx) = mpsc::channel(4);
    let coordinator = mj_core::runtime::spawn(run_relay_coordinator(
        relay.clone(),
        event_rx,
        wake_rx,
        command_tx,
    ));
    event_tx
        .send(RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    event_tx
        .send(agent_output(
            "Reviewing what the agent found",
            "follow-up-1",
        ))
        .unwrap();
    wait_until(
        || harness_turn_open(&relay),
        "agent output at idle did not open a turn",
    )
    .await;

    relay
        .write(move |relay| submit(relay, "prompt-after-stop", prompt("continue with this")))
        .await;
    assert!(
        relay
            .write(move |relay| relay.claim_pending_commands(true).unwrap().is_empty())
            .await
    );
    assert_eq!(
        relay
            .read(move |relay| relay.operational_state().queued_prompts.len())
            .await,
        1,
        "Esc's prompt remains owned by the relay until cancellation settles"
    );

    let start_ordinal = relay
        .write(move |state| {
            let interrupt = state
                .operational_state()
                .turn_controls
                .unwrap()
                .interrupt
                .unwrap();
            let RelayCommand::CancelTurnTarget {
                target: mj_core::relay::TurnInterruptTarget::Autonomous { start_ordinal },
            } = interrupt
            else {
                panic!("Claude must publish its autonomous turn ordinal");
            };
            submit(state, "stop-harness-turn", interrupt);
            start_ordinal
        })
        .await;
    wake_coordinator(&wake_tx);
    let CommandRequest::CancelUnpromptedTurn {
        request_id,
        target:
            mj_core::relay::TurnInterruptTarget::Autonomous {
                start_ordinal: dispatched_ordinal,
            },
    } = next_command(&mut command_rx).await
    else {
        panic!("the autonomous target must reach the ACP command loop");
    };
    assert_eq!(dispatched_ordinal, start_ordinal);
    assert_eq!(request_id, "stop-harness-turn");
    event_tx
        .send(RuntimeEvent::CancelApplied {
            request_id: request_id.clone(),
        })
        .unwrap();
    let mut interrupted = claude_result("task-notification");
    interrupted.subtype = "error_during_execution".into();
    interrupted.is_error = true;
    event_tx
        .send(RuntimeEvent::ClaudeTurnResult(interrupted))
        .unwrap();
    assert_prompt(
        next_command(&mut command_rx).await,
        "prompt-after-stop",
        "continue with this",
    );
    wait_until(
        || !harness_turn_open(&relay),
        "the interrupted cycle's result did not end the turn",
    )
    .await;
    let state = relay.read(move |relay| relay.operational_state()).await;
    assert_eq!(state.execution, RelayExecutionState::Running);
    assert_eq!(
        state
            .active_prompt
            .as_ref()
            .map(|prompt| prompt.command_id.as_str()),
        Some("prompt-after-stop")
    );
    tokio::task::yield_now().await;
    assert!(
        command_rx.try_recv().is_err(),
        "the queued prompt must not be dispatched a second time"
    );
    let starts = relay
        .read(move |relay| {
            relay
                .events_after(0, RELAY_EVENT_GENESIS_DIGEST)
                .unwrap()
                .iter()
                .filter(|event| {
                    matches!(
                        &event.observation,
                        RelayObservation::CommandStarted { command_id, .. }
                            if command_id == "prompt-after-stop"
                    )
                })
                .count()
        })
        .await;
    assert_eq!(starts, 1, "the queued prompt starts exactly once");
    assert!(
        relay.read(move |relay| relay
            .events_after(0, RELAY_EVENT_GENESIS_DIGEST)
            .unwrap()
            .iter()
            .any(|event| matches!(
                &event.observation,
                RelayObservation::CommandCompleted { command_id, .. } if command_id == "stop-harness-turn"
            ))).await,
        "the Stop command completed"
    );

    drop(event_tx);
    drop(wake_tx);
    coordinator.await.unwrap().unwrap();
}

/// R4-2, replayed from the recorded session: `/model haiku` before any
/// prompt made the Claude adapter answer with agent text, the worker opened a
/// turn for it that nothing ever ended, and every stop was "completed" while
/// the session stayed Running.
// Hard-won: c0f3bab: Claude's model-change notice opened a turn that no result could ever settle.
#[tokio::test(start_paused = true)]
async fn a_model_change_answer_opens_no_turn_and_an_unanswered_stop_ends_one() {
    let temp = tempfile::tempdir().unwrap();
    let mut durable = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    durable.set_harness_turn_policy(crate::relay::HarnessTurnPolicy::ClaudeAdapter);
    let relay = Arc::new(RelayCell::new(durable));
    let (event_tx, event_rx) = runtime_event_channel();
    let (wake_tx, wake_rx) = mpsc::channel(1);
    let (command_tx, mut command_rx) = mpsc::channel(4);
    let coordinator = mj_core::runtime::spawn(run_relay_coordinator(
        relay.clone(),
        event_rx,
        wake_rx,
        command_tx,
    ));
    event_tx
        .send(RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();

    relay
        .write(move |relay| {
            submit(
                relay,
                "model-haiku",
                RelayCommand::SetConfig {
                    key: "model".into(),
                    value: "haiku".into(),
                },
            )
        })
        .await;
    wake_coordinator(&wake_tx);
    let CommandRequest::SetConfig { request_id, .. } = next_command(&mut command_rx).await else {
        panic!("the model change must reach the prompt loop");
    };
    // The adapter publishes its notice before it answers the request.
    event_tx
        .send(agent_output(
            "**Auto mode unavailable:** the selected model does not support Auto mode; using Accept edits instead.",
            "auto-mode-notice",
        ))
        .unwrap();
    event_tx
        .send(RuntimeEvent::ConfigApplied {
            request_id,
            key: "model".into(),
            value: "haiku".into(),
            config_options: Vec::new(),
        })
        .unwrap();
    wait_for_relay_state(&relay, |state| {
        state.config.get("model").map(String::as_str) == Some("haiku")
    })
    .await;
    let state = relay.read(move |relay| relay.operational_state()).await;
    assert!(
        state.harness_turn.is_none(),
        "the answer to a model change opened a turn"
    );
    assert_eq!(state.execution, RelayExecutionState::Idle);

    // Any turn Claude Code does not know about must still be stoppable.
    event_tx
        .send(agent_output("Text no cycle will ever settle", "orphan-1"))
        .unwrap();
    wait_until(
        || harness_turn_open(&relay),
        "agent output at idle did not open a turn",
    )
    .await;
    relay
        .write(move |relay| submit(relay, "interrupt-turn", RelayCommand::CancelTurn))
        .await;
    wake_coordinator(&wake_tx);
    let CommandRequest::Cancel { request_id, .. } = next_command(&mut command_rx).await else {
        panic!("the interrupt must reach the prompt loop as a cancel");
    };
    event_tx
        .send(RuntimeEvent::CancelApplied { request_id })
        .unwrap();
    wait_until_async(
        || async {
            relay
                .read(move |relay| relay.unanswered_harness_turn_stop().is_some())
                .await
        },
        "the applied stop was not recorded",
    )
    .await;
    assert!(
        harness_turn_open(&relay),
        "the harness may still answer the stop with its result"
    );
    tokio::time::sleep(crate::relay::HARNESS_TURN_STOP_GRACE).await;
    wait_until(
        || !harness_turn_open(&relay),
        "a stop the harness never answered left the turn running",
    )
    .await;
    assert_eq!(
        relay
            .read(move |relay| relay.operational_state().execution)
            .await,
        RelayExecutionState::Idle
    );

    drop(event_tx);
    drop(wake_tx);
    coordinator.await.unwrap().unwrap();
}

#[tokio::test]
async fn checkpoint_waits_for_current_session_configuration_then_stays_local() {
    let temp = tempfile::tempdir().unwrap();
    let mut durable = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    submit(
        &mut durable,
        "checkpoint-1",
        RelayCommand::BeginCheckpoint {
            reason: Some("test".into()),
            preserves_uncertain_steering: false,
        },
    );
    let relay = Arc::new(RelayCell::new(durable));
    let (event_tx, event_rx) = runtime_event_channel();
    let (wake_tx, wake_rx) = mpsc::channel(1);
    let (command_tx, mut command_rx) = mpsc::channel(1);
    let coordinator = mj_core::runtime::spawn(run_relay_coordinator(
        relay.clone(),
        event_rx,
        wake_rx,
        command_tx,
    ));

    let before_connection = relay.read(move |relay| relay.latest_ordinal()).await;
    event_tx
        .send(RuntimeEvent::Connected {
            agent_name: Some("test-agent".into()),
            agent_version: Some("1".into()),
            protocol_version: Some(ProtocolVersion::V1),
            capabilities: Some(Box::new(AgentCapabilities::default())),
            agent_info: Some(Implementation::new("test-agent", "1")),
            steering_supported: None,
        })
        .unwrap();
    wait_for_relay_state(&relay, |state| state.latest_ordinal > before_connection).await;
    assert!(
        relay
            .read(move |relay| relay.operational_state().checkpoint_barrier.is_none())
            .await,
        "checkpoint became ready before the current ACP session was configured"
    );
    event_tx
        .send(RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();

    wait_for_relay_state(&relay, |state| {
        state.checkpoint_barrier.as_deref() == Some("checkpoint-1")
    })
    .await;
    assert!(matches!(
        command_rx.try_recv(),
        Err(mpsc::error::TryRecvError::Empty)
    ));
    drop(event_tx);
    drop(wake_tx);
    coordinator.await.unwrap().unwrap();
}

#[tokio::test]
async fn checkpoint_waits_for_an_in_flight_config_command() {
    let temp = tempfile::tempdir().unwrap();
    let mut durable = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    submit(
        &mut durable,
        "config-before",
        RelayCommand::SetConfig {
            key: "model".into(),
            value: "test-model".into(),
        },
    );
    submit(
        &mut durable,
        "barrier-after-config",
        RelayCommand::BeginCheckpoint {
            reason: Some("after config".into()),
            preserves_uncertain_steering: false,
        },
    );
    let relay = Arc::new(RelayCell::new(durable));
    let (event_tx, event_rx) = runtime_event_channel();
    let (wake_tx, wake_rx) = mpsc::channel(1);
    let (command_tx, mut command_rx) = mpsc::channel(2);
    let coordinator = mj_core::runtime::spawn(run_relay_coordinator(
        relay.clone(),
        event_rx,
        wake_rx,
        command_tx,
    ));

    event_tx
        .send(RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    assert!(matches!(
        command_rx.recv().await.unwrap(),
        CommandRequest::SetConfig { request_id, .. } if request_id == "config-before"
    ));
    assert!(
        relay
            .read(move |relay| relay.operational_state().checkpoint_barrier.is_none())
            .await,
        "checkpoint became ready before the ACP config command completed"
    );
    event_tx
        .send(RuntimeEvent::ConfigApplied {
            request_id: "config-before".into(),
            key: "model".into(),
            value: "test-model".into(),
            config_options: Vec::new(),
        })
        .unwrap();
    // ConfigApplied carries the ACP response's complete configuration.
    // The coordinator must durably materialize its SessionConfigured
    // observation before admitting the waiting checkpoint.
    tokio::time::timeout(std::time::Duration::from_secs(1), async {
        loop {
            let (state, configured_events) = relay
                .read(|relay| {
                    let state = relay.operational_state();
                    let configured_events = relay
                        .events_after(0, RELAY_EVENT_GENESIS_DIGEST)
                        .unwrap()
                        .iter()
                        .filter(|event| {
                            matches!(
                                event.observation,
                                RelayObservation::SessionConfigured { .. }
                            )
                        })
                        .count();
                    (state, configured_events)
                })
                .await;
            if state.checkpoint_barrier.as_deref() == Some("barrier-after-config")
                && configured_events == 2
            {
                let ready = state
                    .checkpoint_ready
                    .as_ref()
                    .expect("checkpoint is ready");
                assert_eq!(ready.ordinal, state.latest_ordinal);
                assert_eq!(ready.digest, state.latest_digest);
                break;
            }
            tokio::task::yield_now().await;
        }
    })
    .await
    .unwrap();

    relay
        .write(|relay| {
            relay
                .cancel_checkpoint_barrier_on_disconnect("barrier-after-config")
                .unwrap()
        })
        .await;
    event_tx.send(RuntimeEvent::Stopped).unwrap();
    drop(event_tx);
    drop(wake_tx);
    coordinator.await.unwrap().unwrap();
}

/// A checkpoint hands ACP dispatch back as soon as its archive exists, then
/// keeps using the same connection for the transfer. When that connection
/// finally drops, the released barrier is already terminal: cancelling it
/// again would push a spurious interruption into the transcript.
#[tokio::test]
async fn a_released_checkpoint_barrier_is_not_cancelled_when_its_connection_drops() {
    let temp = tempfile::tempdir().unwrap();
    let mut durable = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    submit(
        &mut durable,
        "released-barrier",
        RelayCommand::BeginCheckpoint {
            reason: Some("early release".into()),
            preserves_uncertain_steering: false,
        },
    );
    submit(
        &mut durable,
        "queued-during-transfer",
        RelayCommand::Prompt {
            prompt: vec![ContentBlock::Text(TextContent::new("later"))],
        },
    );
    assert_eq!(durable.claim_pending_commands(true).unwrap().len(), 1);
    durable.record_checkpoint_ready("released-barrier").unwrap();
    let floor_before = durable.operational_state().recovery_floor_ordinal;
    let relay = Arc::new(RelayCell::new(durable));

    let (mut client, server) = tokio::net::UnixStream::pair().unwrap();
    let (wake_tx, _wake_rx) = mpsc::channel(1);
    let served = mj_core::runtime::spawn(unix::serve_client(
        server,
        relay.clone(),
        wake_tx,
        test_credentials(),
        None,
        fatal_reports().0,
    ));
    let request = RelayRequestEnvelope {
        request_id: "release-request".into(),
        protocol_version: RELAY_PROTOCOL_VERSION,
        request: RelayRequest::Submit {
            command_id: "release-command".into(),
            command: RelayCommand::ReleaseCheckpoint {
                barrier_command_id: "released-barrier".into(),
            },
        },
    };
    let mut encoded = serde_json::to_vec(&request).unwrap();
    encoded.push(b'\n');
    client.write_all(&encoded).await.unwrap();
    let response = BufReader::new(&mut client)
        .lines()
        .next_line()
        .await
        .unwrap()
        .unwrap();
    let response: RelayResponseEnvelope = serde_json::from_str(&response).unwrap();
    assert!(
        matches!(
            &response.body,
            RelayResponseBody::Ok {
                payload: RelayResponsePayload::Accepted { command_id, .. }
            } if command_id == "release-command"
        ),
        "relay did not accept the release: {:?}",
        response.body
    );

    // Dropping the connection is exactly what the worker treats as the
    // controller disappearing.
    drop(client);
    served.await.unwrap().unwrap();

    relay
        .write(move |relay| {
            let state = relay.operational_state();
            assert!(state.checkpoint_barrier.is_none());
            assert_eq!(state.recovery_floor_ordinal, floor_before);
            assert!(
                !relay
                    .events_after(0, RELAY_EVENT_GENESIS_DIGEST)
                    .unwrap()
                    .iter()
                    .any(|event| matches!(
                        &event.observation,
                        RelayObservation::CommandInterrupted { command_id, .. }
                            if command_id == "released-barrier"
                    )),
                "the dropped connection cancelled a barrier it had already released"
            );
            let next = relay.claim_pending_commands(true).unwrap();
            assert_eq!(next.len(), 1);
            assert_eq!(next[0].command_id, "queued-during-transfer");
        })
        .await;
}

#[tokio::test]
async fn checkpoint_wake_records_already_queued_runtime_events_first() {
    let temp = tempfile::tempdir().unwrap();
    let relay = Arc::new(RelayCell::new(
        DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap(),
    ));
    let (event_tx, event_rx) = runtime_event_channel();
    let (wake_tx, wake_rx) = mpsc::channel(1);
    let (command_tx, _command_rx) = mpsc::channel(1);
    let coordinator = mj_core::runtime::spawn(run_relay_coordinator(
        relay.clone(),
        event_rx,
        wake_rx,
        command_tx,
    ));
    event_tx
        .send(RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    wait_for_relay_state(&relay, |state| state.latest_ordinal >= 1).await;

    event_tx
        .send(RuntimeEvent::Warning {
            message: "queued before checkpoint wake".into(),
        })
        .unwrap();
    relay
        .write(move |relay| {
            submit(
                relay,
                "checkpoint-after-queued-event",
                RelayCommand::BeginCheckpoint {
                    reason: Some("ordering test".into()),
                    preserves_uncertain_steering: false,
                },
            )
        })
        .await;
    wake_coordinator(&wake_tx);
    wait_for_relay_state(&relay, |state| state.checkpoint_ready.is_some()).await;

    {
        let relay_state = relay_test_snapshot(&relay).await;
        let state = relay_state.operational_state();
        let ready = state
            .checkpoint_ready
            .as_ref()
            .expect("checkpoint is ready");
        assert_eq!(ready.ordinal, state.latest_ordinal);
        assert_eq!(ready.digest, state.latest_digest);
        let events = relay_state
            .events_after(0, RELAY_EVENT_GENESIS_DIGEST)
            .unwrap();
        let warning_ordinal = events
            .iter()
            .find_map(|event| match &event.observation {
                RelayObservation::Warning { message }
                    if message == "queued before checkpoint wake" =>
                {
                    Some(event.ordinal)
                }
                _ => None,
            })
            .expect("queued warning was recorded");
        assert!(warning_ordinal < ready.ordinal);
    }

    relay
        .write(move |relay| {
            relay
                .cancel_checkpoint_barrier_on_disconnect("checkpoint-after-queued-event")
                .unwrap()
        })
        .await;
    event_tx.send(RuntimeEvent::Stopped).unwrap();
    drop(event_tx);
    drop(wake_tx);
    coordinator.await.unwrap().unwrap();
}

#[tokio::test]
async fn checkpoint_submitted_after_earlier_wake_waits_for_queued_runtime_event() {
    let temp = tempfile::tempdir().unwrap();
    let mut durable = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    durable
        .record_observation(RelayObservation::Warning {
            message: "before earlier wake".into(),
        })
        .unwrap();
    let earlier_watermark = durable.latest_ordinal();
    let relay = Arc::new(RelayCell::new(durable));
    let (event_tx, mut event_rx) = runtime_event_channel();
    let (command_tx, _command_rx) = mpsc::channel(1);
    let (shell_events, _shell_events_rx) = mpsc::channel(1);
    let mut user_shells = crate::user_shell::UserShellRegistry::new(
        temp.path().to_path_buf(),
        BTreeMap::new(),
        shell_events,
    );
    let mut in_flight = BTreeMap::new();

    // After an earlier wake sampled `earlier_watermark`, a runtime event enters
    // the queue and a separate connection submits a new BeginCheckpoint.
    event_tx
        .send(RuntimeEvent::Warning {
            message: "queued before later checkpoint".into(),
        })
        .unwrap();
    relay
        .write(|relay| {
            submit(
                relay,
                "later-checkpoint",
                RelayCommand::BeginCheckpoint {
                    reason: Some("watermark test".into()),
                    preserves_uncertain_steering: false,
                },
            );
        })
        .await;

    let mut checkpoint_watermark = earlier_watermark;

    // The earlier wake's watermark must not claim the later checkpoint while
    // the runtime event ahead of it is still buffered in `event_rx`.
    unix::dispatch_pending_async(
        &mut checkpoint_watermark,
        &event_rx,
        &relay,
        &command_tx,
        &mut in_flight,
        true,
        &mut user_shells,
    )
    .await
    .unwrap();
    let state = relay.read(|relay| relay.operational_state()).await;
    assert!(
        state.checkpoint_barrier.is_none() && state.checkpoint_ready.is_none(),
        "later checkpoint must not reuse an earlier wake's drained prefix"
    );

    // Once the queued event is drained and recorded, the checkpoint can seal
    // a cut strictly after that warning, even if a fresh event arrives before
    // the next dispatch attempt once the watermark advances past the checkpoint.
    let queued = event_rx.recv().await.expect("queued warning");
    assert!(matches!(queued, RuntimeEvent::Warning { .. }));
    relay
        .write(|relay| {
            relay
                .record_observation(RelayObservation::Warning {
                    message: "queued before later checkpoint".into(),
                })
                .unwrap();
        })
        .await;
    checkpoint_watermark = relay.read(|relay| relay.latest_ordinal()).await;
    event_tx
        .send(RuntimeEvent::Warning {
            message: "flood event after checkpoint prefix drained".into(),
        })
        .unwrap();
    unix::dispatch_pending_async(
        &mut checkpoint_watermark,
        &event_rx,
        &relay,
        &command_tx,
        &mut in_flight,
        true,
        &mut user_shells,
    )
    .await
    .unwrap();
    let snapshot = relay_test_snapshot(&relay).await;
    let state = snapshot.operational_state();
    assert_eq!(
        state.checkpoint_barrier.as_deref(),
        Some("later-checkpoint")
    );
    let ready = state
        .checkpoint_ready
        .as_ref()
        .expect("checkpoint becomes ready once queued events drain");
    let warning_ordinal = snapshot
        .events_after(0, RELAY_EVENT_GENESIS_DIGEST)
        .unwrap()
        .iter()
        .find_map(|event| match &event.observation {
            RelayObservation::Warning { message }
                if message == "queued before later checkpoint" =>
            {
                Some(event.ordinal)
            }
            _ => None,
        })
        .expect("warning recorded before ready cut");
    assert!(warning_ordinal < ready.ordinal);
}

#[tokio::test]
async fn checkpoint_wake_is_not_starved_by_a_runtime_event_flood() {
    let temp = tempfile::tempdir().unwrap();
    let mut durable = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    submit(
        &mut durable,
        "checkpoint-during-event-flood",
        RelayCommand::BeginCheckpoint {
            reason: Some("event flood fairness".into()),
            preserves_uncertain_steering: false,
        },
    );
    let relay = Arc::new(RelayCell::new(durable));
    let (event_tx, event_rx) = mpsc::channel(8);
    event_tx
        .try_send(RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    for sequence in 0..7 {
        event_tx
            .try_send(RuntimeEvent::Warning {
                message: format!("queued flood event {sequence}"),
            })
            .unwrap();
    }
    let (wake_tx, wake_rx) = mpsc::channel(1);
    wake_coordinator(&wake_tx);
    let (command_tx, _command_rx) = mpsc::channel(1);
    let flood_tx = event_tx.clone();
    let flood = mj_core::runtime::spawn(async move {
        let mut sequence = 7_u64;
        loop {
            if flood_tx
                .send(RuntimeEvent::Warning {
                    message: format!("live flood event {sequence}"),
                })
                .await
                .is_err()
            {
                return;
            }
            sequence += 1;
        }
    });
    let coordinator = mj_core::runtime::spawn(run_relay_coordinator(
        relay.clone(),
        event_rx,
        wake_rx,
        command_tx,
    ));

    tokio::time::timeout(std::time::Duration::from_secs(2), async {
        loop {
            if relay
                .read(move |relay| relay.operational_state().checkpoint_ready.is_some())
                .await
            {
                break;
            }
            tokio::task::yield_now().await;
        }
    })
    .await
    .expect("runtime event flood starved the checkpoint wake");

    flood.abort();
    let _ = flood.await;
    relay
        .write(move |relay| {
            relay
                .cancel_checkpoint_barrier_on_disconnect("checkpoint-during-event-flood")
                .unwrap()
        })
        .await;
    event_tx.send(RuntimeEvent::Stopped).await.unwrap();
    drop(event_tx);
    drop(wake_tx);
    coordinator.await.unwrap().unwrap();
}

#[tokio::test]
async fn checkpoint_freezes_effectful_commands_submitted_after_the_barrier() {
    let temp = tempfile::tempdir().unwrap();
    let mut durable = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    submit(
        &mut durable,
        "barrier-before-config",
        RelayCommand::BeginCheckpoint {
            reason: Some("freeze later work".into()),
            preserves_uncertain_steering: false,
        },
    );
    submit(
        &mut durable,
        "config-after",
        RelayCommand::SetConfig {
            key: "model".into(),
            value: "later-model".into(),
        },
    );
    let relay = Arc::new(RelayCell::new(durable));
    let (event_tx, event_rx) = runtime_event_channel();
    let (wake_tx, wake_rx) = mpsc::channel(1);
    let (command_tx, mut command_rx) = mpsc::channel(2);
    let coordinator = mj_core::runtime::spawn(run_relay_coordinator(
        relay.clone(),
        event_rx,
        wake_rx,
        command_tx,
    ));

    event_tx
        .send(RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    wait_for_relay_state(&relay, |state| {
        state.checkpoint_barrier.as_deref() == Some("barrier-before-config")
    })
    .await;
    assert!(
        tokio::time::timeout(std::time::Duration::from_millis(25), command_rx.recv())
            .await
            .is_err(),
        "a post-barrier ACP command was dispatched before checkpoint completion"
    );

    relay
        .write(move |relay| {
            submit(
                relay,
                "complete-checkpoint",
                RelayCommand::CompleteCheckpoint {
                    barrier_command_id: "barrier-before-config".into(),
                },
            )
        })
        .await;
    wake_coordinator(&wake_tx);
    assert!(matches!(
        command_rx.recv().await.unwrap(),
        CommandRequest::SetConfig { request_id, .. } if request_id == "config-after"
    ));

    event_tx
        .send(RuntimeEvent::CommandRejected {
            request_id: "config-after".into(),
            message: "test shutdown".into(),
            reason: mj_core::event_outcome::OutcomeReason::AdmissionRejected,
        })
        .unwrap();
    event_tx.send(RuntimeEvent::Stopped).unwrap();
    drop(event_tx);
    drop(wake_tx);
    coordinator.await.unwrap().unwrap();
}

/// A served request that cannot be persisted because teardown removed the
/// worker root has to stop the daemon; answering on from memory would keep
/// a closed session apparently alive.
#[tokio::test]
async fn a_removed_worker_root_reports_a_fatal_failure_to_the_daemon() {
    let temp = tempfile::tempdir().unwrap();
    let root = temp.path().join("worker-root");
    let mut durable = DurableRelay::open(&root, SESSION_ID, "1.0.0").unwrap();
    durable
        .record_observation(RelayObservation::Warning {
            message: "before teardown".into(),
        })
        .unwrap();
    let through = durable.latest_ordinal();
    let digest = durable.latest_digest().to_owned();
    let relay = Arc::new(RelayCell::new(durable));
    let (wake_tx, _wake_rx) = mpsc::channel(1);
    let (fatal_tx, mut fatal_rx) = fatal_reports();
    let (server, client) = tokio::net::UnixStream::pair().unwrap();
    let served = mj_core::runtime::spawn(unix::serve_client(
        server,
        relay.clone(),
        wake_tx,
        test_credentials(),
        None,
        fatal_tx,
    ));
    std::fs::remove_dir_all(&root).unwrap();

    let (reader, mut writer) = client.into_split();
    let mut lines = BufReader::new(reader).lines();
    let request = RelayRequestEnvelope {
        request_id: "acknowledge-after-teardown".into(),
        protocol_version: RELAY_PROTOCOL_VERSION,
        request: RelayRequest::Acknowledge {
            through_ordinal: through,
            through_digest: digest,
        },
    };
    let mut encoded = serde_json::to_vec(&request).unwrap();
    encoded.push(b'\n');
    writer.write_all(&encoded).await.unwrap();
    let response: mj_core::relay::RelayResponseEnvelope =
        serde_json::from_str(&lines.next_line().await.unwrap().unwrap()).unwrap();
    assert!(matches!(response.body, RelayResponseBody::Ok { .. }));
    // ACK is deferred; the next durable command exposes the removed root.
    let request = RelayRequestEnvelope {
        request_id: "submit-after-teardown".into(),
        protocol_version: RELAY_PROTOCOL_VERSION,
        request: RelayRequest::Submit {
            command_id: "notice-after-teardown".into(),
            command: RelayCommand::RecordNotice {
                text: "after teardown".into(),
            },
        },
    };
    let mut encoded = serde_json::to_vec(&request).unwrap();
    encoded.push(b'\n');
    writer.write_all(&encoded).await.unwrap();
    let response: mj_core::relay::RelayResponseEnvelope =
        serde_json::from_str(&lines.next_line().await.unwrap().unwrap()).unwrap();
    assert!(
        matches!(
            response.body,
            RelayResponseBody::Error {
                error: RelayProtocolError {
                    code: RelayErrorCode::Internal,
                    ..
                }
            }
        ),
        "{:?}",
        response.body
    );

    let report = fatal_rx.recv().await.expect("the daemon must be told");
    assert!(format!("{report:#}").contains("was removed"), "{report:#}");
    assert!(
        !root.exists(),
        "serving a request recreated the worker root"
    );

    drop(writer);
    drop(lines);
    served.await.unwrap().unwrap();
}

// Hard-won: 656a36132 review: cancelling a checkpoint left its barrier held until queued project-memory I/O finished
// Hard-won: 73b35b226 review: cancelled reads lost their storage failures and task panics.
#[tokio::test]
async fn client_disconnect_during_memory_io_releases_checkpoint_and_runs_queued_prompt() {
    use tracing::instrument::WithSubscriber;

    #[derive(Clone, Default)]
    struct CapturedLog {
        bytes: Arc<std::sync::Mutex<Vec<u8>>>,
        changed: Arc<tokio::sync::Notify>,
    }
    impl std::io::Write for CapturedLog {
        fn write(&mut self, bytes: &[u8]) -> std::io::Result<usize> {
            self.bytes.lock().unwrap().extend_from_slice(bytes);
            self.changed.notify_one();
            Ok(bytes.len())
        }
        fn flush(&mut self) -> std::io::Result<()> {
            Ok(())
        }
    }

    crate::test_support::scoped_log_capture_sees_every_callsite();
    for mode in [
        "queued_read",
        "pipeline",
        "queued_write",
        "running_read",
        "started_write",
        "failed_write",
        "failed_read",
        "panicked_read",
    ] {
        let queued = matches!(mode, "queued_read" | "pipeline" | "queued_write");
        let mutates_memory = matches!(mode, "queued_write" | "started_write" | "failed_write");
        let temp = tempfile::tempdir().unwrap();
        let relay = Arc::new(RelayCell::new(
            DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap(),
        ));
        let (event_tx, event_rx) = runtime_event_channel();
        let (wake_tx, wake_rx) = mpsc::channel(1);
        let (command_tx, mut command_rx) = mpsc::channel(1);
        let coordinator = mj_core::runtime::spawn(run_relay_coordinator(
            relay.clone(),
            event_rx,
            wake_rx,
            command_tx,
        ));
        event_tx
            .send(RuntimeEvent::SessionConfigured {
                config_options: Vec::new(),
            })
            .unwrap();
        let (server, client) = tokio::net::UnixStream::pair().unwrap();
        let mut endpoint = unix::ProjectMemoryEndpoint::new(Some(ProjectMemoryLaunchConfig {
            history_socket: None,
            project_key: "project".into(),
            root: temp.path().join("replica"),
            baseline_root: temp.path().join("baseline"),
            repository_roots: BTreeMap::new(),
            mcp_delivery: ProjectMemoryMcpDelivery::Acp,
        }));
        let (release_io, blocked) = std::sync::mpsc::channel();
        let block = Arc::new(unix::ProjectMemoryIoBlock {
            started: Default::default(),
            release: std::sync::Mutex::new(blocked),
            panic_after_release: mode == "panicked_read",
        });
        let blocked_io = if queued {
            let io = endpoint.io.clone();
            let block = block.clone();
            Some(mj_core::runtime::spawn(async move {
                unix::run_serialized_project_memory_io(
                    &io,
                    &tokio_util::sync::CancellationToken::new(),
                    false,
                    move || {
                        block.started.notify_one();
                        block.release.lock().unwrap().recv().unwrap()?;
                        Ok(())
                    },
                )
                .await
            }))
        } else {
            endpoint.io_block = Some(block.clone());
            None
        };
        if queued {
            block.started.notified().await;
        }
        let mut release_io = Some(release_io);
        let log = CapturedLog::default();
        let writer = log.clone();
        let subscriber = tracing_subscriber::fmt()
            .with_ansi(false)
            .with_writer(move || writer.clone())
            .finish();
        let server_task = mj_core::runtime::spawn(
            unix::serve_client_with_memory(
                server,
                relay.clone(),
                wake_tx.clone(),
                test_credentials(),
                unix::ConnectionRuntime {
                    project_memory: endpoint.clone(),
                    ..Default::default()
                },
                fatal_reports().0,
            )
            .with_subscriber(subscriber),
        );
        let (reader, mut writer) = client.into_split();
        let mut lines = BufReader::new(reader).lines();

        let begin = RelayRequestEnvelope {
            request_id: "begin-checkpoint".into(),
            protocol_version: RELAY_PROTOCOL_VERSION,
            request: RelayRequest::Submit {
                command_id: "checkpoint-1".into(),
                command: RelayCommand::BeginCheckpoint {
                    reason: Some("test disconnect".into()),
                    preserves_uncertain_steering: false,
                },
            },
        };
        let mut encoded = serde_json::to_vec(&begin).unwrap();
        encoded.push(b'\n');
        writer.write_all(&encoded).await.unwrap();
        let response = lines.next_line().await.unwrap().unwrap();
        let response: mj_core::relay::RelayResponseEnvelope =
            serde_json::from_str(&response).unwrap();
        assert!(matches!(response.body, RelayResponseBody::Ok { .. }));
        tokio::time::timeout(std::time::Duration::from_secs(1), async {
            loop {
                if relay.read_blocking(move |relay| {
                    relay.operational_state().checkpoint_barrier.as_deref() == Some("checkpoint-1")
                }) {
                    break;
                }
                tokio::task::yield_now().await;
            }
        })
        .await
        .unwrap();

        let queued_prompt = RelayRequestEnvelope {
            request_id: "queue-prompt".into(),
            protocol_version: RELAY_PROTOCOL_VERSION,
            request: RelayRequest::Submit {
                command_id: "prompt-1".into(),
                command: prompt("runs after disconnect"),
            },
        };
        let mut encoded = serde_json::to_vec(&queued_prompt).unwrap();
        encoded.push(b'\n');
        writer.write_all(&encoded).await.unwrap();
        let response = lines.next_line().await.unwrap().unwrap();
        let response: mj_core::relay::RelayResponseEnvelope =
            serde_json::from_str(&response).unwrap();
        assert!(matches!(response.body, RelayResponseBody::Ok { .. }));

        let installed = mj_core::project_memory::ProjectMemorySnapshot {
            files: BTreeMap::from([("/MEMORY.md".into(), "installed before dispatch\n".into())]),
        };
        let memory = RelayRequestEnvelope {
            request_id: "blocked-memory".into(),
            protocol_version: RELAY_PROTOCOL_VERSION,
            request: if mutates_memory {
                RelayRequest::ReplaceProjectMemoryTree {
                    expected_replica: mj_core::project_memory::ProjectMemorySnapshot::default()
                        .version(),
                    tree: mj_core::relay::ProjectMemoryWireTree::encode(
                        installed.clone(),
                        RELAY_PROTOCOL_VERSION,
                    )
                    .unwrap(),
                }
            } else {
                RelayRequest::ProjectMemoryTransfer {
                    action: mj_core::relay::ProjectMemoryTransferAction::BeginSnapshot,
                }
            },
        };
        let mut encoded = serde_json::to_vec(&memory).unwrap();
        encoded.push(b'\n');
        writer.write_all(&encoded).await.unwrap();
        endpoint.io_requested.notified().await;
        if !queued {
            block.started.notified().await;
        }
        if mode == "pipeline" {
            writer
                .write_all(b"unexpected pipelined request\n")
                .await
                .unwrap();
        }
        writer.shutdown().await.unwrap();
        drop(writer);
        drop(lines);
        endpoint.io_disconnected.notified().await;
        if mutates_memory && !queued {
            assert!(
                !server_task.is_finished(),
                "disconnect detached an admitted write"
            );
            assert_eq!(
                relay.read_blocking(move |relay| relay.operational_state().checkpoint_barrier),
                Some("checkpoint-1".into())
            );
            assert!(matches!(
                command_rx.try_recv(),
                Err(mpsc::error::TryRecvError::Empty)
            ));
            release_io
                .take()
                .unwrap()
                .send(if mode == "failed_write" {
                    Err(anyhow::anyhow!("controlled write failure"))
                } else {
                    Ok(())
                })
                .unwrap();
        }
        let served = tokio::time::timeout(std::time::Duration::from_secs(5), server_task)
            .await
            .expect("disconnect waited for project-memory I/O")
            .unwrap();
        if mode == "pipeline" {
            assert!(served.unwrap_err().to_string().contains("protocol error"));
        } else if mode == "failed_write" {
            assert!(
                served
                    .unwrap_err()
                    .to_string()
                    .contains("controlled write failure")
            );
        } else {
            served.unwrap();
        }

        assert!(
            relay
                .read_blocking(move |relay| relay.operational_state().checkpoint_barrier.is_none())
        );
        assert_prompt(
            tokio::time::timeout(std::time::Duration::from_secs(1), command_rx.recv())
                .await
                .unwrap()
                .unwrap(),
            "prompt-1",
            "runs after disconnect",
        );
        if let Some(blocked_io) = blocked_io {
            assert!(!blocked_io.is_finished());
            release_io.take().unwrap().send(Ok(())).unwrap();
            blocked_io.await.unwrap().unwrap().unwrap().unwrap();
        } else if let Some(release_io) = release_io.take() {
            // A running snapshot can finish after dispatch; wait for its permit
            // before removing its temporary filesystem fixture.
            if mode == "failed_read" {
                std::fs::create_dir_all(temp.path().join("replica")).unwrap();
                std::fs::write(temp.path().join("replica/MEMORY.md"), [0xff]).unwrap();
            }
            release_io.send(Ok(())).unwrap();
        }
        drop(endpoint.io.acquire().await.unwrap());
        let message = match mode {
            "failed_read" => Some("read memory snapshot document /MEMORY.md"),
            "panicked_read" => Some("controlled read panic"),
            _ => None,
        };
        if let Some(message) = message {
            wait_for("cancelled memory read failure report", async {
                loop {
                    let changed = log.changed.notified();
                    if String::from_utf8_lossy(&log.bytes.lock().unwrap()).contains(message) {
                        break;
                    }
                    changed.await;
                }
            })
            .await;
        }
        if mode == "failed_read" {
            std::fs::remove_file(temp.path().join("replica/MEMORY.md")).unwrap();
        }
        let expected = if mode == "started_write" {
            installed
        } else {
            Default::default()
        };
        for directory in ["replica", "baseline"] {
            assert_eq!(
                mj_core::project_memory::ProjectMemoryStore::new(temp.path().join(directory))
                    .snapshot()
                    .unwrap(),
                expected
            );
        }
        assert!(relay.read_blocking(move |relay| {
            relay
                .events_after(0, RELAY_EVENT_GENESIS_DIGEST)
                .unwrap()
                .iter()
                .any(|event| {
                    matches!(
                        &event.observation,
                        RelayObservation::CommandInterrupted { command_id, .. }
                            if command_id == "checkpoint-1"
                    )
                })
        }));

        event_tx
            .send(RuntimeEvent::CommandRejected {
                request_id: "prompt-1".into(),
                message: "test shutdown".into(),
                reason: mj_core::event_outcome::OutcomeReason::AdmissionRejected,
            })
            .unwrap();
        drop(event_tx);
        drop(wake_tx);
        coordinator.await.unwrap().unwrap();
    }
}

#[tokio::test]
async fn relay_client_rejects_unknown_envelope_fields_without_disconnect() {
    let temp = tempfile::tempdir().unwrap();
    let relay = Arc::new(RelayCell::new(
        DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap(),
    ));
    let (wake_tx, _wake_rx) = mpsc::channel(1);
    let (server, client) = tokio::net::UnixStream::pair().unwrap();
    let server_task = mj_core::runtime::spawn(unix::serve_client(
        server,
        relay,
        wake_tx,
        test_credentials(),
        None,
        fatal_reports().0,
    ));
    let (reader, mut writer) = client.into_split();
    let mut lines = BufReader::new(reader).lines();

    writer
            .write_all(
                b"{\"request_id\":\"retired\",\"protocol_version\":1,\"controller_store_id\":\"old\",\"request\":{\"method\":\"status\"}}\n",
            )
            .await
            .unwrap();
    let rejected: RelayResponseEnvelope =
        serde_json::from_str(&lines.next_line().await.unwrap().unwrap()).unwrap();
    assert!(matches!(
        rejected.body,
        RelayResponseBody::Error {
            error: RelayProtocolError {
                code: RelayErrorCode::InvalidRequest,
                ..
            }
        }
    ));

    let status = RelayRequestEnvelope {
        request_id: "valid-after-invalid".into(),
        protocol_version: RELAY_PROTOCOL_VERSION,
        request: RelayRequest::Status,
    };
    let mut encoded = serde_json::to_vec(&status).unwrap();
    encoded.push(b'\n');
    writer.write_all(&encoded).await.unwrap();
    let accepted: RelayResponseEnvelope =
        serde_json::from_str(&lines.next_line().await.unwrap().unwrap()).unwrap();
    assert!(matches!(
        accepted.body,
        RelayResponseBody::Ok {
            payload: RelayResponsePayload::Status(_)
        }
    ));

    writer.shutdown().await.unwrap();
    drop(writer);
    drop(lines);
    server_task.await.unwrap().unwrap();
}

#[tokio::test]
async fn an_unknown_relay_method_is_named_in_its_rejection() {
    let temp = tempfile::tempdir().unwrap();
    let relay = Arc::new(RelayCell::new(
        DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap(),
    ));
    let (wake_tx, _wake_rx) = mpsc::channel(1);
    let (server, client) = tokio::net::UnixStream::pair().unwrap();
    let server_task = mj_core::runtime::spawn(unix::serve_client(
        server,
        relay,
        wake_tx,
        test_credentials(),
        None,
        fatal_reports().0,
    ));
    let (reader, mut writer) = client.into_split();
    let mut lines = BufReader::new(reader).lines();

    writer
            .write_all(
                b"{\"request_id\":\"future\",\"protocol_version\":1,\"request\":{\"method\":\"subscribe\",\"params\":{\"after_seq\":0}}}\n",
            )
            .await
            .unwrap();
    let rejected: RelayResponseEnvelope =
        serde_json::from_str(&lines.next_line().await.unwrap().unwrap()).unwrap();
    assert_eq!(rejected.request_id, "future");
    let RelayResponseBody::Error { error } = rejected.body else {
        panic!("an unknown method must be rejected");
    };
    assert_eq!(error.code, RelayErrorCode::InvalidRequest);
    assert!(
        error.message.contains("does not support method") && error.message.contains("subscribe"),
        "{}",
        error.message
    );

    // The connection is a protocol boundary, not a casualty of the
    // rejection: the next request is still served.
    let status = RelayRequestEnvelope {
        request_id: "after-unknown-method".into(),
        protocol_version: RELAY_PROTOCOL_VERSION,
        request: RelayRequest::Status,
    };
    let mut encoded = serde_json::to_vec(&status).unwrap();
    encoded.push(b'\n');
    writer.write_all(&encoded).await.unwrap();
    let accepted: RelayResponseEnvelope =
        serde_json::from_str(&lines.next_line().await.unwrap().unwrap()).unwrap();
    assert!(matches!(
        accepted.body,
        RelayResponseBody::Ok {
            payload: RelayResponsePayload::Status(_)
        }
    ));

    writer.shutdown().await.unwrap();
    drop(writer);
    drop(lines);
    server_task.await.unwrap().unwrap();
}

#[tokio::test]
async fn disconnect_between_close_and_checkpoint_completion_dispatches_close() {
    let temp = tempfile::tempdir().unwrap();
    let relay = Arc::new(RelayCell::new(
        DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap(),
    ));
    let (event_tx, event_rx) = runtime_event_channel();
    let (wake_tx, wake_rx) = mpsc::channel(1);
    let (command_tx, mut command_rx) = mpsc::channel(1);
    let coordinator = mj_core::runtime::spawn(run_relay_coordinator(
        relay.clone(),
        event_rx,
        wake_rx,
        command_tx,
    ));
    event_tx
        .send(RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    let (server, client) = tokio::net::UnixStream::pair().unwrap();
    let server_task = mj_core::runtime::spawn(unix::serve_client(
        server,
        relay.clone(),
        wake_tx.clone(),
        test_credentials(),
        None,
        fatal_reports().0,
    ));
    let (reader, mut writer) = client.into_split();
    let mut lines = BufReader::new(reader).lines();

    let begin = RelayRequestEnvelope {
        request_id: "begin-close-checkpoint".into(),
        protocol_version: RELAY_PROTOCOL_VERSION,
        request: RelayRequest::Submit {
            command_id: "barrier-before-close".into(),
            command: RelayCommand::BeginCheckpoint {
                reason: Some("disconnect race".into()),
                preserves_uncertain_steering: false,
            },
        },
    };
    let mut encoded = serde_json::to_vec(&begin).unwrap();
    encoded.push(b'\n');
    writer.write_all(&encoded).await.unwrap();
    let response = lines.next_line().await.unwrap().unwrap();
    let response: mj_core::relay::RelayResponseEnvelope = serde_json::from_str(&response).unwrap();
    assert!(matches!(response.body, RelayResponseBody::Ok { .. }));
    wait_for_relay_state(&relay, |state| state.checkpoint_ready.is_some()).await;
    let expected = relay
        .read(move |relay| relay.operational_state().checkpoint_ready.unwrap())
        .await;

    let close = RelayRequestEnvelope {
        request_id: "queue-exact-close".into(),
        protocol_version: RELAY_PROTOCOL_VERSION,
        request: RelayRequest::Submit {
            command_id: "close-after-barrier".into(),
            command: RelayCommand::Close {
                barrier_command_id: "barrier-before-close".into(),
                expected,
            },
        },
    };
    let mut encoded = serde_json::to_vec(&close).unwrap();
    encoded.push(b'\n');
    writer.write_all(&encoded).await.unwrap();
    let response = lines.next_line().await.unwrap().unwrap();
    let response: mj_core::relay::RelayResponseEnvelope = serde_json::from_str(&response).unwrap();
    assert!(matches!(response.body, RelayResponseBody::Ok { .. }));

    writer.shutdown().await.unwrap();
    drop(writer);
    drop(lines);
    server_task.await.unwrap().unwrap();

    assert!(matches!(
        tokio::time::timeout(std::time::Duration::from_secs(1), command_rx.recv())
            .await
            .unwrap()
            .unwrap(),
        CommandRequest::Close { request_id } if request_id == "close-after-barrier"
    ));
    event_tx
        .send(RuntimeEvent::CloseApplied {
            request_id: "close-after-barrier".into(),
        })
        .unwrap();
    wait_for_relay_state(&relay, |state| {
        state.execution == RelayExecutionState::Closed
    })
    .await;
    event_tx.send(RuntimeEvent::Stopped).unwrap();
    drop(event_tx);
    drop(wake_tx);
    coordinator.await.unwrap().unwrap();
}

#[tokio::test]
async fn relay_v1_client_disconnect_does_not_own_command_execution() {
    let temp = tempfile::tempdir().unwrap();
    let relay = Arc::new(RelayCell::new(
        DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap(),
    ));
    let (event_tx, event_rx) = runtime_event_channel();
    let (wake_tx, wake_rx) = mpsc::channel(1);
    let (command_tx, mut command_rx) = mpsc::channel(1);
    let coordinator = mj_core::runtime::spawn(run_relay_coordinator(
        relay.clone(),
        event_rx,
        wake_rx,
        command_tx,
    ));
    event_tx
        .send(RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    let (server, client) = tokio::net::UnixStream::pair().unwrap();
    let server_task = mj_core::runtime::spawn(unix::serve_client(
        server,
        relay,
        wake_tx.clone(),
        test_credentials(),
        None,
        fatal_reports().0,
    ));
    let (reader, mut writer) = client.into_split();
    let request = RelayRequestEnvelope {
        request_id: "submit".into(),
        protocol_version: RELAY_PROTOCOL_VERSION,
        request: RelayRequest::Submit {
            command_id: "prompt-1".into(),
            command: prompt("continues offline"),
        },
    };
    let mut encoded = serde_json::to_vec(&request).unwrap();
    encoded.push(b'\n');
    writer.write_all(&encoded).await.unwrap();
    drop(writer);
    drop(reader);
    // The response write may win or lose the close race; command
    // execution must not depend on it.
    let _ = server_task.await.unwrap();

    assert_prompt(
        tokio::time::timeout(std::time::Duration::from_secs(1), command_rx.recv())
            .await
            .unwrap()
            .unwrap(),
        "prompt-1",
        "continues offline",
    );
    event_tx
        .send(RuntimeEvent::CommandRejected {
            request_id: "prompt-1".into(),
            message: "test shutdown".into(),
            reason: mj_core::event_outcome::OutcomeReason::AdmissionRejected,
        })
        .unwrap();
    drop(event_tx);
    drop(wake_tx);
    coordinator.await.unwrap().unwrap();
}

#[tokio::test]
async fn closed_relay_stays_attachable_after_the_acp_runtime_stops() {
    let temp = tempfile::tempdir().unwrap();
    let mut durable = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    submit(
        &mut durable,
        "barrier-before-close",
        RelayCommand::BeginCheckpoint {
            reason: Some("close test".into()),
            preserves_uncertain_steering: false,
        },
    );
    let claimed = durable.claim_pending_commands(true).unwrap();
    assert!(matches!(
        claimed.as_slice(),
        [mj_core::relay::ClaimedRelayCommand {
            command_id,
            command: RelayCommand::BeginCheckpoint { .. },
            ..
        }] if command_id == "barrier-before-close"
    ));
    durable
        .record_checkpoint_ready("barrier-before-close")
        .unwrap();
    let expected = durable
        .operational_state()
        .checkpoint_ready
        .expect("checkpoint is ready");
    submit(
        &mut durable,
        "close-command",
        RelayCommand::Close {
            barrier_command_id: "barrier-before-close".into(),
            expected,
        },
    );
    submit(
        &mut durable,
        "complete-checkpoint",
        RelayCommand::CompleteCheckpoint {
            barrier_command_id: "barrier-before-close".into(),
        },
    );
    let claimed = durable.claim_pending_commands(true).unwrap();
    assert!(matches!(
        claimed.as_slice(),
        [mj_core::relay::ClaimedRelayCommand {
            command_id,
            command: RelayCommand::Close { .. },
            ..
        }] if command_id == "close-command"
    ));
    durable
        .record_command_completed("close-command", mj_core::relay::RelayCommandOutcome::Closed)
        .unwrap();
    durable
        .record_observation(RelayObservation::Closed)
        .unwrap();
    let relay = Arc::new(RelayCell::new(durable));

    let socket = temp.path().join("closed-relay.sock");
    let (listener, _socket_guard) =
        mj_core::local_sockets::bind_owned_local_listener(&socket).unwrap();
    let (wake_tx, wake_rx) = mpsc::channel(1);
    drop(wake_rx);
    let (fatal_tx, fatal_rx) = fatal_reports();
    let terminal = mj_core::runtime::spawn(unix::serve_terminal_relay(
        listener,
        relay.clone(),
        wake_tx,
        test_credentials(),
        unix::ConnectionRuntime::default(),
        fatal_tx,
        fatal_rx,
    ));
    let stream = tokio::net::UnixStream::connect(&socket).await.unwrap();
    let (reader, mut writer) = stream.into_split();
    let request = RelayRequestEnvelope {
        request_id: "attach-closed-relay".into(),
        protocol_version: RELAY_PROTOCOL_VERSION,
        request: RelayRequest::Attach {
            after_ordinal: 0,
            after_digest: RELAY_EVENT_GENESIS_DIGEST.into(),
            known_state_digest: None,
        },
    };
    let mut encoded = serde_json::to_vec(&request).unwrap();
    encoded.push(b'\n');
    writer.write_all(&encoded).await.unwrap();
    let response = BufReader::new(reader)
        .lines()
        .next_line()
        .await
        .unwrap()
        .unwrap();
    let response: mj_core::relay::RelayResponseEnvelope = serde_json::from_str(&response).unwrap();
    let state = match response.body {
        RelayResponseBody::Ok {
            payload: RelayResponsePayload::Attached { state, .. },
        } => state,
        body => panic!("closed relay did not accept attach: {body:?}"),
    };
    assert_eq!(state.execution, RelayExecutionState::Closed);

    writer.shutdown().await.unwrap();
    terminal.abort();
    assert!(terminal.await.unwrap_err().is_cancelled());
}

#[tokio::test]
async fn daemon_restart_serves_a_closed_relay_without_starting_acp() {
    let temp = tempfile::tempdir().unwrap();
    let mut durable = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    submit(
        &mut durable,
        "barrier-before-restart-close",
        RelayCommand::BeginCheckpoint {
            reason: Some("closed restart test".into()),
            preserves_uncertain_steering: false,
        },
    );
    let barrier = durable.claim_pending_commands(true).unwrap();
    assert!(matches!(
        barrier.as_slice(),
        [mj_core::relay::ClaimedRelayCommand {
            command_id,
            command: RelayCommand::BeginCheckpoint { .. },
            ..
        }] if command_id == "barrier-before-restart-close"
    ));
    durable
        .record_checkpoint_ready("barrier-before-restart-close")
        .unwrap();
    let expected = durable
        .operational_state()
        .checkpoint_ready
        .expect("checkpoint is ready");
    submit(
        &mut durable,
        "close-before-daemon-restart",
        RelayCommand::Close {
            barrier_command_id: "barrier-before-restart-close".into(),
            expected,
        },
    );
    submit(
        &mut durable,
        "complete-before-daemon-restart",
        RelayCommand::CompleteCheckpoint {
            barrier_command_id: "barrier-before-restart-close".into(),
        },
    );
    let close = durable.claim_pending_commands(true).unwrap();
    assert!(matches!(
        close.as_slice(),
        [mj_core::relay::ClaimedRelayCommand {
            command_id,
            command: RelayCommand::Close { .. },
            ..
        }] if command_id == "close-before-daemon-restart"
    ));
    durable
        .record_command_completed(
            "close-before-daemon-restart",
            mj_core::relay::RelayCommandOutcome::Closed,
        )
        .unwrap();
    let closed_frontier = durable.latest_ordinal();
    drop(durable);

    let mut config = launch_config("profile-home-that-must-not-be-used");
    config.bridge_command = temp.path().join("missing-acp-bridge");
    config.cwd = temp.path().to_owned();
    let root = temp.path().to_owned();
    let daemon = mj_core::runtime::spawn(unix::run_daemon(root.clone(), config));
    let stream = tokio::time::timeout(std::time::Duration::from_secs(10), async {
        loop {
            match tokio::net::UnixStream::connect(root.join("control.sock")).await {
                Ok(stream) => break stream,
                Err(_) if daemon.is_finished() => {
                    panic!("closed relay daemon stopped during startup")
                }
                Err(_) => tokio::time::sleep(std::time::Duration::from_millis(10)).await,
            }
        }
    })
    .await
    .unwrap();
    let (reader, mut writer) = stream.into_split();
    let request = RelayRequestEnvelope {
        request_id: "status-after-closed-restart".into(),
        protocol_version: RELAY_PROTOCOL_VERSION,
        request: RelayRequest::Status,
    };
    let mut encoded = serde_json::to_vec(&request).unwrap();
    encoded.push(b'\n');
    // Pipeline a second observation before reading either reply. The real
    // Unix server must drain buffered frames in order without another send.
    let mut second = serde_json::to_vec(&RelayRequestEnvelope {
        request_id: "pipelined-history".into(),
        protocol_version: RELAY_PROTOCOL_VERSION,
        request: RelayRequest::HistoryRequests,
    })
    .unwrap();
    second.push(b'\n');
    encoded.extend(second);
    writer.write_all(&encoded).await.unwrap();
    let mut lines = BufReader::new(reader).lines();
    let response = lines.next_line().await.unwrap().unwrap();
    let second: RelayResponseEnvelope =
        serde_json::from_str(&lines.next_line().await.unwrap().unwrap()).unwrap();
    assert_eq!(second.request_id, "pipelined-history");
    assert!(matches!(
        second.body,
        RelayResponseBody::Ok {
            payload: RelayResponsePayload::HistoryRequests { .. }
        }
    ));
    let response: RelayResponseEnvelope = serde_json::from_str(&response).unwrap();
    let state = match response.body {
        RelayResponseBody::Ok {
            payload: RelayResponsePayload::Status(state),
        } => state,
        body => panic!("closed relay did not serve status after restart: {body:?}"),
    };
    assert_eq!(state.execution, RelayExecutionState::Closed);
    assert_eq!(state.latest_ordinal, closed_frontier);
    assert!(!root.join("acp-supervisor.json").exists());
    // Session teardown reads this file to stop the daemon before it
    // deletes the root out from under it.
    assert_eq!(
        std::fs::read_to_string(root.join(WORKER_PID_FILE))
            .unwrap()
            .trim(),
        std::process::id().to_string()
    );

    writer.shutdown().await.unwrap();
    daemon.abort();
    assert!(daemon.await.unwrap_err().is_cancelled());
}

#[tokio::test]
async fn daemon_restart_records_one_marker_after_recovering_in_flight_work() {
    let temp = tempfile::tempdir().unwrap();
    let root = temp.path().to_owned();
    let mut relay = DurableRelay::open(&root, SESSION_ID, "1.0.0").unwrap();
    submit(&mut relay, "prompt-before-restart", prompt("keep working"));
    assert_eq!(relay.claim_pending_commands(true).unwrap().len(), 1);
    drop(relay);

    let mut config = launch_config(temp.path().join("profile").to_str().unwrap());
    config.cwd = temp.path().to_owned();
    expect_daemon_launch_failure(&root, config).await;

    let reopened = DurableRelay::open(&root, SESSION_ID, "1.0.0").unwrap();
    let events = reopened
        .events_after(0, RELAY_EVENT_GENESIS_DIGEST)
        .unwrap();
    let interrupted = events
        .iter()
        .position(|event| {
            matches!(
                &event.observation,
                RelayObservation::CommandInterrupted { command_id, .. }
                    if command_id == "prompt-before-restart"
            )
        })
        .expect("restart recovery interrupts the old prompt");
    let markers = events
        .iter()
        .enumerate()
        .filter(|(_, event)| matches!(event.observation, RelayObservation::SessionRestarted))
        .map(|(index, _)| index)
        .collect::<Vec<_>>();
    assert_eq!(markers.len(), 1);
    assert!(interrupted < markers[0]);
    assert_eq!(
        reopened.operational_state().execution,
        RelayExecutionState::Idle
    );
}

// Hard-won: #1515: two relay locks in LaunchSpec field initializers deadlocked startup.
#[tokio::test]
async fn first_daemon_start_does_not_record_a_restart_marker() {
    let temp = tempfile::tempdir().unwrap();
    let root = temp.path().to_owned();
    let mut config = launch_config(temp.path().join("profile").to_str().unwrap());
    config.cwd = temp.path().to_owned();
    expect_daemon_launch_failure(&root, config).await;

    let reopened = DurableRelay::open(&root, SESSION_ID, "1.0.0").unwrap();
    assert!(
        !reopened
            .events_after(0, RELAY_EVENT_GENESIS_DIGEST)
            .unwrap()
            .iter()
            .any(|event| matches!(event.observation, RelayObservation::SessionRestarted))
    );
}

#[tokio::test]
async fn restored_relay_seed_records_a_restart_marker() {
    let temp = tempfile::tempdir().unwrap();
    let root = temp.path().to_owned();
    std::fs::write(
        mj_core::relay::restored_relay_seed_path(&root),
        serde_json::to_vec(&mj_core::relay::RestoredRelaySeed {
            uncertain_steering: None,
            pending_prompt_context: None,
            command_ledger: None,
            assessment_state: None,
            notification_stack: None,
            event_frontier: 0,
            event_frontier_digest: RELAY_EVENT_GENESIS_DIGEST.into(),
            queued_prompts: Vec::new(),
            accepted_config: Default::default(),
            native_session_unused: false,
            mailbox: None,
            native_use_evidence: None,
        })
        .unwrap(),
    )
    .unwrap();
    let mut config = launch_config(temp.path().join("profile").to_str().unwrap());
    config.cwd = temp.path().to_owned();
    expect_daemon_launch_failure(&root, config).await;

    let reopened = DurableRelay::open(&root, SESSION_ID, "1.0.0").unwrap();
    let markers = reopened
        .events_after(0, RELAY_EVENT_GENESIS_DIGEST)
        .unwrap()
        .into_iter()
        .filter(|event| matches!(event.observation, RelayObservation::SessionRestarted))
        .count();
    assert_eq!(markers, 1);
}

/// I1-6: the restored relay starts with the model and effort the archived
/// session accepted, so the first bridge start pins them.
#[test]
fn a_restored_relay_seed_supplies_the_accepted_model_and_effort() {
    let temp = tempfile::tempdir().unwrap();
    let root = temp.path().to_owned();
    std::fs::write(
        mj_core::relay::restored_relay_seed_path(&root),
        serde_json::to_vec(&mj_core::relay::RestoredRelaySeed {
            uncertain_steering: None,
            pending_prompt_context: None,
            command_ledger: None,
            assessment_state: None,
            notification_stack: None,
            event_frontier: 0,
            event_frontier_digest: RELAY_EVENT_GENESIS_DIGEST.into(),
            queued_prompts: Vec::new(),
            accepted_config: [
                ("model".to_owned(), "opus[1m]".to_owned()),
                ("effort".to_owned(), "high".to_owned()),
            ]
            .into_iter()
            .collect(),
            native_session_unused: false,
            mailbox: None,
            native_use_evidence: None,
        })
        .unwrap(),
    )
    .unwrap();
    let relay = DurableRelay::open(&root, SESSION_ID, "1.0.0").unwrap();
    let state = relay.operational_state();
    let accepted =
        crate::acp::AcceptedSessionConfig::from_configuration(&state.config, &state.config_options);
    assert_eq!(accepted.model.as_deref(), Some("opus[1m]"));
    assert_eq!(accepted.effort.as_deref(), Some("high"));
}

/// I2-7: a session suspended before any prompt resumed on a relay restored
/// from its checkpoint, with the native identity arriving in the launch
/// configuration. The worker counted that identity as used because its own
/// journal had not created it, so when Codex answered "thread not found" it
/// refused to start a fresh thread. The checkpoint now says the session was
/// never prompted, and that holds until the replacement opens.
// Hard-won: 0bb9439: a never-prompted session restored from checkpoint was wrongly treated as used native history.
#[test]
fn a_restored_never_prompted_session_may_replace_its_native_session() {
    for native_session_unused in [true, false] {
        let temp = tempfile::tempdir().unwrap();
        let root = temp.path().to_owned();
        std::fs::write(
            mj_core::relay::restored_relay_seed_path(&root),
            serde_json::to_vec(&mj_core::relay::RestoredRelaySeed {
                uncertain_steering: None,
                pending_prompt_context: None,
                command_ledger: None,
                assessment_state: None,
                notification_stack: None,
                event_frontier: 7,
                event_frontier_digest: "b".repeat(64),
                queued_prompts: Vec::new(),
                accepted_config: Default::default(),
                native_session_unused,
                mailbox: None,
                native_use_evidence: None,
            })
            .unwrap(),
        )
        .unwrap();
        let mut config = launch_config(temp.path().join("profile").to_str().unwrap());
        config.native_session_id = Some("missing-thread".into());

        for _worker_start in 0..2 {
            let mut relay = DurableRelay::open(&root, SESSION_ID, "1.0.0").unwrap();
            unix::record_imported_native_identity(&config, &mut relay).unwrap();
            assert_eq!(
                unix::select_resume_session(&config, &relay).as_deref(),
                Some("missing-thread")
            );
            assert_eq!(
                relay.native_session_may_have_history(),
                !native_session_unused,
                "unused={native_session_unused}"
            );
        }

        let mut relay = DurableRelay::open(&root, SESSION_ID, "1.0.0").unwrap();
        relay
            .record_observation(RelayObservation::SessionOpened {
                native_session_id: "replacement".into(),
                resumed: false,
                native_continuity_lost: false,
                replaced_unused_native_session_id: None,
            })
            .unwrap();
        assert!(
            !relay.native_session_may_have_history(),
            "the replacement opened here and has not been used (unused={native_session_unused})"
        );
    }
}

/// Codex rebuilds a resumed thread from the launch request, so the bridge has
/// to start with the model this session accepted or the resume reports a
/// mismatch. That pin belongs to the bridge's environment and nowhere else.
#[tokio::test]
async fn a_codex_resume_launches_its_bridge_on_the_accepted_model() {
    use agent_client_protocol::v1::schema::{
        SessionConfigOption, SessionConfigOptionCategory, SessionConfigSelectOption,
    };

    let temp = tempfile::tempdir().unwrap();
    let root = temp.path().join("relay");
    let mut relay = DurableRelay::open(&root, SESSION_ID, "1.0.0").unwrap();
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: vec![
                SessionConfigOption::select(
                    "model",
                    "Model",
                    "deepseek-flash",
                    vec![
                        SessionConfigSelectOption::new("deepseek-flash", "Flash"),
                        SessionConfigSelectOption::new("deepseek-v4-pro", "Pro"),
                    ],
                )
                .category(SessionConfigOptionCategory::Model),
            ],
        })
        .unwrap();
    relay
        .record_observation(RelayObservation::ConfigurationUpdated {
            key: "model".into(),
            value: "deepseek-flash".into(),
        })
        .unwrap();
    drop(relay);

    let mut config = launch_config(temp.path().join("profile").to_str().unwrap());
    config.cwd = temp.path().to_owned();
    config.bridge_command = stub_runtime_bridge(temp.path());
    config.environment.insert(
        "CODEX_CONFIG".into(),
        r#"{"default_permissions":"project","tui":"never"}"#.into(),
    );
    expect_daemon_launch_failure(&root, config).await;

    let spec = AcpSupervisorSpec::read(&root.join("acp-supervisor.json")).unwrap();
    let pinned: serde_json::Value =
        serde_json::from_str(&spec.environment["CODEX_CONFIG"]).unwrap();
    assert_eq!(pinned["model"], "deepseek-flash");
    assert_eq!(pinned["default_permissions"], "project");
    assert_eq!(pinned["tui"], "never");
}

/// Issue 1217: a sub-agent's Codex thread started on the profile default and
/// was switched to its spawn model before the first turn, and that first
/// request was refused over the connection Codex had prewarmed for the
/// default. A new session's bridge now starts on the model it was created
/// for, and a model the session accepted afterwards still wins.
#[tokio::test]
async fn a_new_codex_session_launches_its_bridge_on_its_creation_model() {
    use agent_client_protocol::v1::schema::{
        SessionConfigOption, SessionConfigOptionCategory, SessionConfigSelectOption,
    };

    let pinned_model = async |accepted: Option<&'static str>| {
        let temp = tempfile::tempdir().unwrap();
        let root = temp.path().join("relay");
        if let Some(accepted) = accepted {
            let mut relay = DurableRelay::open(&root, SESSION_ID, "1.0.0").unwrap();
            relay
                .record_observation(RelayObservation::SessionConfigured {
                    config_options: vec![
                        SessionConfigOption::select(
                            "model",
                            "Model",
                            accepted,
                            vec![
                                SessionConfigSelectOption::new(accepted, "Accepted"),
                                SessionConfigSelectOption::new("gpt-6-luna", "Luna"),
                            ],
                        )
                        .category(SessionConfigOptionCategory::Model),
                    ],
                })
                .unwrap();
            relay
                .record_observation(RelayObservation::ConfigurationUpdated {
                    key: "model".into(),
                    value: accepted.into(),
                })
                .unwrap();
        }
        let mut config = launch_config(temp.path().join("profile").to_str().unwrap());
        config.cwd = temp.path().to_owned();
        config.bridge_command = stub_runtime_bridge(temp.path());
        config.initial_model = Some("gpt-6-luna".into());
        expect_daemon_launch_failure(&root, config).await;
        let spec = AcpSupervisorSpec::read(&root.join("acp-supervisor.json")).unwrap();
        let pinned: serde_json::Value =
            serde_json::from_str(&spec.environment["CODEX_CONFIG"]).unwrap();
        pinned["model"].as_str().unwrap().to_owned()
    };

    assert_eq!(pinned_model(None).await, "gpt-6-luna");
    assert_eq!(pinned_model(Some("gpt-6-astra")).await, "gpt-6-astra");
}

// Hard-won: ac93f8ce9: the managed-child marker was re-read after the environment filter removed it, so no override applied
#[tokio::test]
async fn a_worker_launch_applies_profile_overrides_only_to_managed_subagents() {
    use mj_core::worker_launch::SESSION_MANAGED_SUBAGENT_ENV;

    let codex_features = [
        "apps",
        "plugins",
        "remote_plugin",
        "tool_suggest",
        "image_generation",
    ];
    for harness in [HarnessKind::Codex, HarnessKind::Claude] {
        for managed in [false, true] {
            let temp = tempfile::tempdir().unwrap();
            let root = temp.path().join("worker");
            let home = root.join("profile");
            std::fs::create_dir_all(&home).unwrap();
            let claude_settings = home.join("settings.json");
            let codex_config = home.join("config.toml");
            if harness == HarnessKind::Codex {
                let mut contents = String::from("[features]\n");
                for feature in codex_features {
                    contents.push_str(&format!("{feature} = true\n"));
                }
                std::fs::write(&codex_config, contents).unwrap();
            } else {
                std::fs::write(
                    &claude_settings,
                    r#"{"promptSuggestionEnabled":true,"disableClaudeAiConnectors":false,"outputStyle":"Explanatory"}"#,
                )
                .unwrap();
            }

            let mut config = launch_config(home.to_str().unwrap());
            config.harness = harness;
            config.cwd = temp.path().to_owned();
            config.bridge_command = stub_runtime_bridge(temp.path());
            config.no_github_credentials = true;
            config.environment.clear();
            config
                .environment
                .insert("HOME".into(), temp.path().to_str().unwrap().into());
            harness.configure_staged_home_environment(&home, &mut config.environment);
            if managed {
                config
                    .environment
                    .insert(SESSION_MANAGED_SUBAGENT_ENV.into(), "1".into());
            }
            expect_daemon_launch_failure(&root, config).await;

            let spec = AcpSupervisorSpec::read(&root.join("acp-supervisor.json")).unwrap();
            assert_eq!(spec.environment[harness.home_env()], home.to_str().unwrap());
            assert!(!spec.environment.contains_key(SESSION_MANAGED_SUBAGENT_ENV));
            if harness == HarnessKind::Codex {
                let body = std::fs::read_to_string(&codex_config).unwrap();
                let config: toml::Table = toml::from_str(&body).unwrap();
                for feature in codex_features {
                    assert_eq!(
                        config["features"][feature].as_bool(),
                        Some(!managed),
                        "Codex {feature}, managed={managed}",
                    );
                }
            } else {
                let body = std::fs::read(&claude_settings).unwrap();
                let settings: serde_json::Value = serde_json::from_slice(&body).unwrap();
                assert_eq!(
                    settings["promptSuggestionEnabled"].as_bool(),
                    Some(!managed)
                );
                assert_eq!(
                    settings["disableClaudeAiConnectors"].as_bool(),
                    Some(managed)
                );
                assert_eq!(
                    settings["outputStyle"].as_str(),
                    Some(if managed { "Concise" } else { "Explanatory" })
                );
                assert_eq!(
                    spec.environment
                        .get("DISABLE_AUTOUPDATER")
                        .map(String::as_str),
                    managed.then_some("1"),
                    "Claude bridge, managed={managed}",
                );
                assert_eq!(
                    spec.environment
                        .get("CLAUDE_CODE_SILENT_TURN_REMINDER")
                        .map(String::as_str),
                    managed.then_some("false"),
                    "Claude bridge, managed={managed}",
                );
            }
        }
    }
}

/// #1160: the controller leaves a ChatGPT Codex profile's API key settings out
/// of the launch, but the worker adds the target's own login environment, which
/// only it can see. The bridge's spec names the variables so the supervisor
/// removes them from that as well, and never carries them itself.
// Hard-won: c4e2838: API-key environment inherited by the target reached a ChatGPT Codex profile.
#[tokio::test]
async fn a_worker_passes_the_excluded_variables_to_its_bridge() {
    let temp = tempfile::tempdir().unwrap();
    let root = temp.path().join("relay");
    let mut config = launch_config(temp.path().join("profile").to_str().unwrap());
    config.cwd = temp.path().to_owned();
    config.bridge_command = stub_runtime_bridge(temp.path());
    config.excluded_environment = vec!["CODEX_API_KEY".into(), "OPENAI_API_KEY".into()];
    // As a target setting would put it there, past the controller.
    config
        .environment
        .insert("OPENAI_API_KEY".into(), "sk-svcacct-target".into());
    expect_daemon_launch_failure(&root, config).await;

    let spec = AcpSupervisorSpec::read(&root.join("acp-supervisor.json")).unwrap();
    assert_eq!(
        spec.excluded_environment,
        [
            "CODEX_API_KEY".to_owned(),
            "OPENAI_API_KEY".to_owned(),
            mj_core::jev::FASTINO_KEY_ENVIRONMENT.to_owned(),
            "MJ_REVIEW_GATE".to_owned()
        ]
    );
    assert!(!spec.environment.contains_key("OPENAI_API_KEY"));
}

/// The supervisor removes the excluded variables after it merges the login
/// environment, so neither a launch setting nor a target's shell profile can
/// hand the bridge an API key. Other variables pass through.
// Hard-won: c4e2838: a shell profile could reintroduce API-key variables after launch configuration filtering.
#[tokio::test]
async fn the_acp_bridge_never_sees_an_excluded_variable() {
    let temp = tempfile::tempdir().unwrap();
    let observed = temp.path().join("observed");
    let script = format!(
        "printf '%s|%s|%s\\n' \"${{OPENAI_API_KEY-unset}}\" \"${{CODEX_API_KEY-unset}}\" \"${{KEPT-unset}}\" > {}",
        mj_core::targets::posix_quote(&observed.to_string_lossy())
    );
    let spec = AcpSupervisorSpec {
        command: "/bin/sh".into(),
        args: vec!["-c".into(), script],
        environment: BTreeMap::from([
            ("OPENAI_API_KEY".into(), "sk-svcacct-test".into()),
            ("CODEX_API_KEY".into(), "sk-test".into()),
            ("KEPT".into(), "yes".into()),
        ]),
        excluded_environment: mj_core::config::CODEX_CREDENTIAL_ENVIRONMENT
            .map(str::to_owned)
            .to_vec(),
        cwd: temp.path().to_owned(),
        harness_lease: None,
        node_lease: None,
    };
    let (supervisor_stdin, _held_stdin) = tokio::io::duplex(64);

    unix::run_acp_supervisor_with_streams(spec, supervisor_stdin, tokio::io::sink())
        .await
        .unwrap();

    assert_eq!(
        std::fs::read_to_string(observed).unwrap(),
        "unset|unset|yes\n"
    );
}

// Hard-won: a4c6fe269: login environment composition could restore GitHub Enterprise tokens.
#[tokio::test]
async fn supervisor_excludes_private_keys_after_environment_composition() {
    let temp = tempfile::tempdir().unwrap();
    let observed = temp.path().join("observed");
    let mut config = launch_config(temp.path().join("profile").to_str().unwrap());
    config.no_github_credentials = true;
    config.cwd = temp.path().to_owned();
    config.bridge_command = "/bin/sh".into();
    config.bridge_args = vec![
        "-c".into(),
        format!(
            "printf '%s|%s|%s|%s|%s' \"${{GH_TOKEN-unset}}\" \"${{GITHUB_TOKEN-unset}}\" \"${{GH_ENTERPRISE_TOKEN-unset}}\" \"${{GITHUB_ENTERPRISE_TOKEN-unset}}\" \"${{MJ_JEV_FASTINO_KEY-unset}}\" > {}",
            mj_core::targets::posix_quote(&observed.to_string_lossy()),
        ),
    ];
    let mut spec = AcpSupervisorSpec::from(&config);
    let path = temp.path().join("supervisor.json");
    spec.write_spec(&path).unwrap();
    spec = AcpSupervisorSpec::read(&path).unwrap();
    // The supervisor composes this with the login environment before applying
    // its exclusions; tokens from either source must be absent from the child.
    for name in mj_core::credentials::GITHUB_AUTHENTICATION_ENVIRONMENT {
        spec.environment
            .insert(name.into(), "reintroduced-secret".into());
    }
    spec.environment.insert(
        mj_core::jev::FASTINO_KEY_ENVIRONMENT.into(),
        "fastino-private".into(),
    );
    let (supervisor_stdin, _held_stdin) = tokio::io::duplex(64);
    unix::run_acp_supervisor_with_streams(spec, supervisor_stdin, tokio::io::sink())
        .await
        .unwrap();
    assert_eq!(
        std::fs::read_to_string(observed).unwrap(),
        "unset|unset|unset|unset|unset"
    );
}

#[tokio::test]
async fn acp_supervisor_notices_child_exit_while_a_descendant_holds_stdout_open() {
    let temp = tempfile::tempdir().unwrap();
    let spec = AcpSupervisorSpec {
        command: "/bin/sh".into(),
        args: vec!["-c".into(), "sleep 30 & exit 17".into()],
        environment: Default::default(),
        excluded_environment: Vec::new(),
        cwd: temp.path().to_owned(),
        harness_lease: None,
        node_lease: None,
    };
    let (supervisor_stdin, _held_stdin) = tokio::io::duplex(64);

    let error = tokio::time::timeout(
        std::time::Duration::from_secs(2),
        unix::run_acp_supervisor_with_streams(spec, supervisor_stdin, tokio::io::sink()),
    )
    .await
    .expect("the supervisor must observe the bridge process itself")
    .expect_err("the bridge exits unsuccessfully");
    assert!(
        format!("{error:#}").contains("exit status: 17"),
        "unexpected supervisor error: {error:#}"
    );
}

// Hard-won: 68ad78d60: an unrelated fork kept the supervisor lease locked until exec.
#[tokio::test]
async fn acp_supervisor_holds_the_managed_node_lease_for_the_process_tree() {
    let temp = tempfile::tempdir().unwrap();
    let lease_path = temp.path().join("node/.lease");
    std::fs::create_dir_all(lease_path.parent().unwrap()).unwrap();
    let ready = temp.path().join("ready");
    let script = format!(
        "touch {}; read line",
        mj_core::targets::posix_quote(&ready.to_string_lossy())
    );
    let spec = AcpSupervisorSpec {
        command: "/bin/sh".into(),
        args: vec!["-c".into(), script],
        environment: Default::default(),
        excluded_environment: Vec::new(),
        cwd: temp.path().to_owned(),
        harness_lease: None,
        node_lease: Some(lease_path.clone()),
    };
    let (supervisor_stdin, held_stdin) = tokio::io::duplex(64);
    let task = mj_core::runtime::spawn(unix::run_acp_supervisor_with_streams(
        spec,
        supervisor_stdin,
        tokio::io::sink(),
    ));

    wait_for("the supervised child to start", async {
        while !ready.exists() {
            tokio::time::sleep(std::time::Duration::from_millis(10)).await;
        }
    })
    .await;
    let contender = std::fs::OpenOptions::new()
        .read(true)
        .write(true)
        .open(&lease_path)
        .unwrap();
    assert!(
        matches!(contender.try_lock(), Err(std::fs::TryLockError::WouldBlock)),
        "the supervisor must hold the managed Node.js lease while the child runs"
    );
    drop(contender);

    // Keep an unrelated child between fork and exec. CLOEXEC cannot release
    // its inherited copy of the supervisor's lease until we let it exec.
    use std::os::fd::AsRawFd;
    use std::os::unix::process::CommandExt;
    let (parent, forked) = std::os::unix::net::UnixStream::pair().unwrap();
    parent.set_nonblocking(true).unwrap();
    let mut parent = tokio::net::UnixStream::from_std(parent).unwrap();
    let parent_fd = parent.as_raw_fd();
    let unrelated = mj_core::runtime::spawn_blocking(move || {
        // `/bin/true` does not exist on macOS; `/usr/bin/true` is on every
        // Unix under test (Windows CI compiles tests without running them).
        let mut command = std::process::Command::new("/usr/bin/true");
        let fd = forked.as_raw_fd();
        // SAFETY: only async-signal-safe close/read/write run in the child;
        // forked stays alive until spawn completes, and EOF also unblocks it.
        unsafe {
            command.pre_exec(move || {
                // The child must not hold the peer that sends its EOF.
                libc::close(parent_fd);
                let mut byte = 1_u8;
                if libc::write(fd, (&byte as *const u8).cast(), 1) != 1 {
                    return Err(std::io::Error::last_os_error());
                }
                if libc::read(fd, (&mut byte as *mut u8).cast(), 1) < 0 {
                    return Err(std::io::Error::last_os_error());
                }
                Ok(())
            });
        }
        command.spawn().unwrap().wait().unwrap()
    });
    tokio::time::timeout(crate::test_support::IO_TIMEOUT, parent.read_u8())
        .await
        .expect("unrelated child did not fork")
        .unwrap();

    drop(held_stdin);
    tokio::time::timeout(std::time::Duration::from_secs(2), task)
        .await
        .expect("supervisor did not stop after its input closed")
        .unwrap()
        .unwrap();

    let released = std::fs::OpenOptions::new()
        .read(true)
        .write(true)
        .open(lease_path)
        .unwrap();
    let released = released.try_lock();
    // Probe while the inherited descriptor is still held, then release and
    // reap the fixture even when the assertion is going to fail.
    parent.write_all(&[1]).await.unwrap();
    assert!(unrelated.await.unwrap().success());
    released.expect("the supervisor released the Node.js lease");
}

#[tokio::test]
async fn acp_bridge_keeps_the_configured_github_wrapper_and_drops_inherited_tokens() {
    let temp = tempfile::tempdir().unwrap();
    let bin = temp.path().join("bin");
    std::fs::create_dir(&bin).unwrap();
    let wrapper = bin.join("gh");
    mj_core::test_hooks::install_fake_command(&bin, "gh", "#!/bin/sh\nexit 0\n");
    let observed = temp.path().join("observed");
    let script = format!(
        "printf '%s\\n%s|%s\\n' \"$(command -v gh)\" \"${{GH_TOKEN-unset}}\" \"${{GITHUB_TOKEN-unset}}\" > {}",
        mj_core::targets::posix_quote(&observed.to_string_lossy())
    );
    let spec = AcpSupervisorSpec {
        command: "/bin/sh".into(),
        args: vec!["-c".into(), script],
        environment: BTreeMap::from([
            ("PATH".into(), format!("{}:/usr/bin:/bin", bin.display())),
            ("GH_TOKEN".into(), "stale-token".into()),
            ("GITHUB_TOKEN".into(), "also-stale".into()),
        ]),
        excluded_environment: Vec::new(),
        cwd: temp.path().to_owned(),
        harness_lease: None,
        node_lease: None,
    };
    let (supervisor_stdin, _held_stdin) = tokio::io::duplex(64);

    unix::run_acp_supervisor_with_streams(spec, supervisor_stdin, tokio::io::sink())
        .await
        .unwrap();

    assert_eq!(
        std::fs::read_to_string(observed).unwrap(),
        format!("{}\nunset|unset\n", wrapper.display())
    );
}

/// Opening the relay recovers its journal in place, so a second daemon has
/// to detect the live one before it can rewrite files the first is using.
#[tokio::test]
async fn a_live_worker_stops_a_second_daemon_before_it_touches_durable_state() {
    let temp = tempfile::tempdir().unwrap();
    let root = temp.path().to_owned();
    let mut relay = DurableRelay::open(&root, SESSION_ID, "1.0.0").unwrap();
    relay
        .record_observation(RelayObservation::Warning {
            message: "recorded by the live worker".into(),
        })
        .unwrap();
    drop(relay);

    let paths = ["relay.db", "relay.db-wal", mj_core::relay::RELAY_STATE_FILE];
    let before: Vec<_> = paths
        .iter()
        .map(|name| {
            let path = root.join(name);
            std::fs::read(&path)
                .ok()
                .map(|bytes| (bytes, std::fs::metadata(path).unwrap().modified().unwrap()))
        })
        .collect();
    let exit_record = root.join("worker-exit.json");
    std::fs::write(&exit_record, b"{\"reason\":\"earlier life\"}").unwrap();
    let _live = tokio::net::UnixListener::bind(root.join("control.sock")).unwrap();

    let error = unix::run_daemon(root.clone(), launch_config("/profile"))
        .await
        .unwrap_err();

    assert!(
        format!("{error:#}").contains("a worker is already running"),
        "{error:#}"
    );
    let after: Vec<_> = paths
        .iter()
        .map(|name| {
            let path = root.join(name);
            std::fs::read(&path)
                .ok()
                .map(|bytes| (bytes, std::fs::metadata(path).unwrap().modified().unwrap()))
        })
        .collect();
    assert_eq!(
        before, after,
        "the second daemon touched durable relay state"
    );
    assert!(
        exit_record.exists(),
        "the live worker's exit record was cleared"
    );
    assert!(
        !root.join(WORKER_PID_FILE).exists(),
        "the second daemon claimed a root it does not own"
    );
}

/// Teardown needs the PID of the daemon that owns the root right now, not
/// of one that died earlier.
#[test]
fn the_worker_pidfile_replaces_a_previous_daemons_claim() {
    let temp = tempfile::tempdir().unwrap();
    let pidfile = temp.path().join(WORKER_PID_FILE);
    std::fs::write(&pidfile, "999999999\n").unwrap();

    unix::write_worker_pidfile(temp.path(), std::process::id()).unwrap();

    assert_eq!(
        std::fs::read_to_string(&pidfile).unwrap().trim(),
        std::process::id().to_string()
    );
}

#[tokio::test]
async fn oversized_response_is_rejected_before_writing() {
    let (server, _client) = tokio::net::UnixStream::pair().unwrap();
    let (_, mut writer) = server.into_split();
    let response = RelayResponseEnvelope {
        request_id: "oversized".into(),
        protocol_version: RELAY_PROTOCOL_VERSION,
        body: RelayResponseBody::Error {
            error: RelayProtocolError {
                code: RelayErrorCode::Internal,
                message: "x".repeat(mj_core::relay::MAX_FRAME_BYTES),
                retryable: false,
                detail: None,
            },
        },
    };

    let error = unix::write_response(&mut writer, &response)
        .await
        .unwrap_err();
    assert!(error.to_string().contains("response frame is too large"));
}

#[tokio::test]
async fn request_line_limit_is_enforced_while_the_line_is_read() {
    let maximum = 64 * 1024;
    let exact_input = [vec![b'1'; maximum], b"\nnext\n".to_vec()].concat();
    let mut exact = BufReader::new(exact_input.as_slice());
    let line = unix::read_bounded_line(&mut exact, maximum)
        .await
        .unwrap()
        .unwrap();
    assert_eq!(line.len(), maximum);
    assert!(line.bytes().all(|byte| byte == b'1'));
    assert_eq!(
        unix::read_bounded_line(&mut exact, maximum).await.unwrap(),
        Some("next".into())
    );

    let oversized_input = vec![b'9'; maximum + 1];
    let mut oversized = BufReader::with_capacity(4, oversized_input.as_slice());
    let error = unix::read_bounded_line(&mut oversized, maximum)
        .await
        .unwrap_err();
    assert!(error.to_string().contains("request frame is too large"));
}

#[test]
fn repeated_dispatch_wakes_coalesce_to_one_pending_token() {
    let temp = tempfile::tempdir().unwrap();
    let relay = Arc::new(RelayCell::new(
        DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap(),
    ));
    let (wake_tx, mut wake_rx) = mpsc::channel(1);

    for _ in 0..10_000 {
        unix::wake_dispatch(&relay, &wake_tx).unwrap();
    }
    assert_eq!(wake_rx.try_recv(), Ok(()));
    assert!(matches!(
        wake_rx.try_recv(),
        Err(mpsc::error::TryRecvError::Empty)
    ));
}

#[tokio::test]
async fn coordinator_failure_waits_for_peer_cleanup_and_preserves_the_cause() {
    let shutdown = tokio_util::sync::CancellationToken::new();
    let stopped = Arc::new(std::sync::atomic::AtomicBool::new(false));
    let peer_shutdown = shutdown.clone();
    let peer_stopped = stopped.clone();
    let mut peer = mj_core::runtime::spawn(async move {
        peer_shutdown.cancelled().await;
        tokio::time::sleep(std::time::Duration::from_millis(25)).await;
        peer_stopped.store(true, std::sync::atomic::Ordering::Release);
        Ok(())
    });
    let error = unix::stop_peer_and_return(
        &mut peer,
        &shutdown,
        anyhow::anyhow!("original coordinator failure"),
        "relay coordinator failed",
    )
    .await
    .unwrap_err();
    assert!(stopped.load(std::sync::atomic::Ordering::Acquire));
    assert!(peer.is_finished());
    assert!(format!("{error:#}").contains("original coordinator failure"));
}

#[test]
fn resume_uses_the_latest_recorded_identity_before_the_launch_identity() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "native-relay".into(),
            resumed: true,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    let mut config = launch_config("/var/lib/hel/profiles/session");
    assert_eq!(
        unix::select_resume_session(&config, &relay).as_deref(),
        Some("native-relay")
    );
    config.native_session_id = Some("native-explicit".into());
    assert_eq!(
        unix::select_resume_session(&config, &relay).as_deref(),
        Some("native-relay")
    );
    relay
        .record_observation(RelayObservation::ConfigurationUpdated {
            key: "model".into(),
            value: "old-harness-model".into(),
        })
        .unwrap();
    relay
        .record_observation(RelayObservation::ConfigurationUpdated {
            key: "effort".into(),
            value: "old-harness-effort".into(),
        })
        .unwrap();
    assert_eq!(
        unix::accepted_config_for_boot(&config, &relay, Some("native-relay"))
            .model
            .as_deref(),
        Some("old-harness-model")
    );
    config.parked_move = Some(mj_core::worker_launch::ParkedMoveLaunch {
        operation_id: "identity-move".into(),
        discard_native_session_id: Some("native-relay".into()),
        prompt_context: None,
        discard_queued_prompts: false,
        quota_continuation: None,
    });
    assert_eq!(unix::select_resume_session(&config, &relay), None);
    assert_eq!(
        unix::accepted_config_for_boot(&config, &relay, None),
        mj_core::acp::AcceptedSessionConfig::default()
    );
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "new-harness".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    relay
        .record_observation(RelayObservation::ConfigurationUpdated {
            key: "model".into(),
            value: "new-harness-model".into(),
        })
        .unwrap();
    assert_eq!(
        unix::select_resume_session(&config, &relay).as_deref(),
        Some("new-harness")
    );
    assert_eq!(
        unix::accepted_config_for_boot(&config, &relay, Some("new-harness"))
            .model
            .as_deref(),
        Some("new-harness-model")
    );
}

// Hard-won: #1704: cross-harness Move left the old harness's model in the worker journal
#[test]
fn launch_changes_retire_the_accepted_pair_for_later_worker_starts() {
    let temp = tempfile::tempdir().unwrap();
    let pair = |model: Option<&str>, effort: Option<&str>| mj_core::acp::AcceptedSessionConfig {
        model: model.map(Into::into),
        effort: effort.map(Into::into),
    };
    let record = |relay: &mut DurableRelay, key: &str, value: &str| {
        relay
            .record_observation(RelayObservation::ConfigurationUpdated {
                key: key.into(),
                value: value.into(),
            })
            .unwrap();
    };
    let open = || DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    // Worker start: adopt the committed launch, then seed the shared view.
    let start = |relay: &mut DurableRelay, launch: &WorkerLaunchConfig, thread: &str| {
        relay.adopt_launch(launch).unwrap();
        let accepted = unix::accepted_config_for_boot(launch, relay, Some(thread));
        *relay.accepted_config().lock().unwrap() = accepted.clone();
        accepted
    };

    let mut launch = launch_config("/var/lib/hel/profiles/session");
    launch.harness = HarnessKind::Antigravity;
    let mut relay = open();
    start(&mut relay, &launch, "gemini-thread");
    record(&mut relay, "model", "gemini-4-neon");
    record(&mut relay, "effort", "high");
    *relay.accepted_config().lock().unwrap() = pair(Some("gemini-4-neon"), Some("high"));

    // A reload that names a new initial model supersedes only the model, in
    // the journal and in the running worker's view.
    launch.initial_model = Some("gemini-next".into());
    relay.adopt_launch(&launch).unwrap();
    assert_eq!(
        *relay.accepted_config().lock().unwrap(),
        pair(None, Some("high"))
    );
    assert_eq!(
        unix::accepted_config_for_boot(&launch, &relay, Some("gemini-thread")),
        pair(None, Some("high"))
    );
    record(&mut relay, "model", "gemini-4-neon");
    record(&mut relay, "effort", "high");
    // A later launch that names no initial model keeps the accepted model.
    launch.initial_model = None;
    drop(relay);
    let mut relay = open();
    assert_eq!(
        start(&mut relay, &launch, "gemini-thread"),
        pair(Some("gemini-4-neon"), Some("high"))
    );

    // The live sequence: an in-place Move to Claude commits its launch, and
    // the worker exits before adopting it. The next start settles it.
    launch.harness = HarnessKind::Claude;
    drop(relay);
    let mut relay = open();
    assert_eq!(
        start(&mut relay, &launch, "gemini-thread"),
        pair(None, None)
    );
    drop(relay);
    let mut relay = open();
    assert_eq!(
        start(&mut relay, &launch, "claude-thread"),
        pair(None, None)
    );

    // A parked Move that discards the native thread boots without the pair;
    // committing the Move retires it for every later start too.
    record(&mut relay, "model", "opus");
    record(&mut relay, "effort", "xhigh");
    relay
        .apply_parked_move_launch(&mj_core::worker_launch::ParkedMoveLaunch {
            operation_id: "parked-move".into(),
            discard_native_session_id: Some("claude-thread".into()),
            prompt_context: None,
            discard_queued_prompts: false,
            quota_continuation: None,
        })
        .unwrap();
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "destination-thread".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    drop(relay);
    let mut relay = open();
    assert_eq!(
        start(&mut relay, &launch, "destination-thread"),
        pair(None, None)
    );
}

#[test]
fn a_queued_prompt_keeps_the_unused_codex_thread_eligible_for_replacement() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "unused".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    submit(
        &mut relay,
        "first-prompt",
        prompt("keep this queued prompt"),
    );
    let mut config = launch_config("/profile");
    config.native_session_id = Some("unused".into());
    // ACP still needs the original identity so it can name the thread it replaces.
    assert_eq!(
        unix::select_resume_session(&config, &relay).as_deref(),
        Some("unused")
    );
    assert_eq!(
        relay.native_session_history(),
        crate::relay::NativeSessionHistory::CreatedHereUnused
    );
    assert_eq!(
        relay.operational_state().active_prompt.unwrap().command_id,
        "first-prompt"
    );
}

#[test]
fn an_imported_native_identity_is_recorded_as_used_at_startup() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    let mut config = launch_config("/profile");
    config.native_session_id = Some("imported".into());
    unix::record_imported_native_identity(&config, &mut relay).unwrap();
    assert!(relay.native_session_may_have_history());
    assert_eq!(
        unix::select_resume_session(&config, &relay).as_deref(),
        Some("imported")
    );

    // A thread this journal opened itself is not imported, even when the
    // launch configuration still names it.
    let temp = tempfile::tempdir().unwrap();
    let mut local = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    local
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "imported".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    unix::record_imported_native_identity(&config, &mut local).unwrap();
    assert!(!local.native_session_may_have_history());
}

#[test]
fn a_used_native_session_is_reported_as_used_after_a_worker_restart() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "used".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    // What the ACP layer reports when the agent sends content or a prompt is
    // transmitted.
    let mut in_flight = BTreeMap::new();
    unix::record_runtime_event(
        &Arc::new(RelayCell::new(relay)),
        &mut in_flight,
        RuntimeEvent::NativeSessionUsed,
    )
    .unwrap();
    let relay = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    assert!(relay.native_session_may_have_history());
}

/// A history that seals several journal segments and overflows one replay
/// page, so an attach against it really reads and decompresses from disk.
fn paged_relay_history(root: &Path, events: usize) -> DurableRelay {
    let mut relay = DurableRelay::open(root, SESSION_ID, "1.0.0").unwrap();
    for index in 0..events {
        relay
            .record_observation(RelayObservation::Warning {
                message: format!("{index:04}:{}", "x".repeat(64 * 1024)),
            })
            .unwrap();
    }
    relay
}

fn attach_frame(request_id: &str, after_ordinal: u64, after_digest: &str) -> Vec<u8> {
    let mut encoded = serde_json::to_vec(&RelayRequestEnvelope {
        request_id: request_id.to_owned(),
        protocol_version: RELAY_PROTOCOL_VERSION,
        request: RelayRequest::Attach {
            after_ordinal,
            after_digest: after_digest.to_owned(),
            known_state_digest: None,
        },
    })
    .unwrap();
    encoded.push(b'\n');
    encoded
}

/// Records small observations through the relay lock until it is stopped,
/// reporting how many landed and the worst time it ever waited for the
/// lock. The wait is the contention this test is about; the append's own
/// fsync is deliberately left out of it.
struct LiveRecorder {
    stop: Arc<std::sync::atomic::AtomicBool>,
    task: mj_core::runtime::JoinHandle<(u64, std::time::Duration)>,
}

impl LiveRecorder {
    fn start(relay: Arc<RelayCell>) -> Self {
        // Sample the lock often enough that a page read cannot hide in the
        // gaps, but append rarely enough that the fsync per event neither
        // dominates the sampling nor grows the active segment far enough
        // to seal it under the reader.
        const SAMPLES_PER_RECORD: u64 = 8;
        const RECORD_LIMIT: u64 = 512;
        let stop = Arc::new(std::sync::atomic::AtomicBool::new(false));
        let recorder_stop = stop.clone();
        let task = mj_core::runtime::spawn_blocking(move || {
            let mut samples = 0_u64;
            let mut recorded = 0_u64;
            let mut worst_wait = std::time::Duration::ZERO;
            while !recorder_stop.load(std::sync::atomic::Ordering::Relaxed) {
                let waiting = std::time::Instant::now();
                let (next_worst_wait, next_recorded) = relay.write_blocking(move |guard| {
                    let worst_wait = worst_wait.max(waiting.elapsed());
                    let mut recorded = recorded;
                    if samples.is_multiple_of(SAMPLES_PER_RECORD) && recorded < RECORD_LIMIT {
                        guard
                            .record_observation(RelayObservation::Warning {
                                message: format!("live-{recorded}"),
                            })
                            .unwrap();
                        recorded += 1;
                    }
                    (worst_wait, recorded)
                });
                worst_wait = next_worst_wait;
                recorded = next_recorded;
                samples += 1;
                std::thread::sleep(std::time::Duration::from_micros(200));
            }
            (recorded, worst_wait)
        });
        Self { stop, task }
    }

    async fn stop(self) -> (u64, std::time::Duration) {
        self.stop.store(true, std::sync::atomic::Ordering::Relaxed);
        self.task.await.unwrap()
    }
}

/// Controllers are supposed to come and go without perturbing the session.
/// A catch-up over a long offline history reads page after page from disk
/// and decompresses sealed segments; doing that under the relay lock stops
/// the coordinator from recording ACP events, and once its bounded channel
/// fills the agent's turn stops with it.
#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn a_replaying_controller_does_not_stall_live_event_recording() {
    let temp = tempfile::tempdir().unwrap();
    let durable = paged_relay_history(temp.path(), 80);
    let frontier = durable.latest_ordinal();
    let relay = Arc::new(RelayCell::new(durable));

    let (mut client, server) = tokio::net::UnixStream::pair().unwrap();
    let (wake_tx, _wake_rx) = mpsc::channel(1);
    let served = mj_core::runtime::spawn(unix::serve_client(
        server,
        relay.clone(),
        wake_tx,
        test_credentials(),
        None,
        fatal_reports().0,
    ));

    let recorder = LiveRecorder::start(relay.clone());
    client
        .write_all(&attach_frame("catch-up", 0, RELAY_EVENT_GENESIS_DIGEST))
        .await
        .unwrap();
    let response = BufReader::new(&mut client)
        .lines()
        .next_line()
        .await
        .unwrap()
        .unwrap();
    let (recorded, worst_wait) = recorder.stop().await;

    let response: RelayResponseEnvelope = serde_json::from_str(&response).unwrap();
    let RelayResponseBody::Ok {
        payload:
            RelayResponsePayload::Attached {
                events,
                through_ordinal,
                ..
            },
    } = response.body
    else {
        panic!("catch-up attach failed: {:?}", response.body);
    };
    assert!(
        !events.is_empty() && through_ordinal < frontier,
        "this history should need several pages: {through_ordinal} of {frontier}"
    );

    // What one page costs to assemble, measured on this machine with
    // nothing else running. Serving it under the relay lock would make a
    // recorder wait about this long; serving it off the lock costs a
    // recorder only the plan capture.
    let page_cost = std::time::Instant::now();
    let _ = unix::handle_request(
        &relay,
        RelayRequestEnvelope {
            request_id: "page-cost".into(),
            protocol_version: RELAY_PROTOCOL_VERSION,
            request: RelayRequest::Attach {
                after_ordinal: 0,
                after_digest: RELAY_EVENT_GENESIS_DIGEST.into(),
                known_state_digest: None,
            },
        },
        None,
    )
    .await
    .unwrap();
    let page_cost = page_cost.elapsed();
    assert!(
        page_cost >= std::time::Duration::from_millis(10),
        "a page assembled in {page_cost:?}; too cheap to say anything about contention"
    );
    assert!(recorded > 0, "no event was recorded during the replay");
    assert!(
        worst_wait * 3 < page_cost,
        "recording waited {worst_wait:?} for a page that takes {page_cost:?} to assemble: \
             the page is being read under the relay lock"
    );

    drop(client);
    served.await.unwrap().unwrap();
}

/// Catch-up must continue making progress while new events are recorded.
#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn a_catch_up_completes_while_live_events_are_recorded() {
    let temp = tempfile::tempdir().unwrap();
    let durable = paged_relay_history(temp.path(), 96);
    let target = durable.latest_ordinal();
    let relay = Arc::new(RelayCell::new(durable));

    // Write large events as fast as the durable path allows.
    let stop = Arc::new(std::sync::atomic::AtomicBool::new(false));
    let writer_relay = relay.clone();
    let writer_stop = stop.clone();
    let (started_tx, started_rx) = tokio::sync::oneshot::channel();
    let writer = mj_core::runtime::spawn_blocking(move || {
        let mut started = Some(started_tx);
        let mut written = 0_u64;
        while !writer_stop.load(std::sync::atomic::Ordering::Relaxed) && written < 24 {
            writer_relay.write_blocking(move |relay| {
                relay
                    .record_observation(RelayObservation::Warning {
                        message: format!("{written:04}:{}", "y".repeat(256 * 1024)),
                    })
                    .unwrap();
            });
            written += 1;
            if let Some(started) = started.take() {
                let _ = started.send(());
            }
        }
        written
    });

    started_rx.await.unwrap();
    let mut cursor = (0_u64, RELAY_EVENT_GENESIS_DIGEST.to_owned());
    let mut pages = 0_usize;
    while cursor.0 < target {
        let body = unix::handle_request(
            &relay,
            RelayRequestEnvelope {
                request_id: format!("concurrent-page-{pages}"),
                protocol_version: RELAY_PROTOCOL_VERSION,
                request: RelayRequest::Attach {
                    after_ordinal: cursor.0,
                    after_digest: cursor.1.clone(),
                    known_state_digest: None,
                },
            },
            None,
        )
        .await
        .unwrap()
        .body;
        let RelayResponseBody::Ok {
            payload:
                RelayResponsePayload::Attached {
                    through_ordinal,
                    through_digest,
                    ..
                },
        } = body
        else {
            panic!("page {pages} of a catch-up under concurrent recording failed: {body:?}");
        };
        assert!(
            through_ordinal > cursor.0,
            "page {pages} made no progress from event {}",
            cursor.0
        );
        cursor = (through_ordinal, through_digest);
        let ack = unix::handle_request(
            &relay,
            RelayRequestEnvelope {
                request_id: format!("concurrent-ack-{pages}"),
                protocol_version: RELAY_PROTOCOL_VERSION,
                request: RelayRequest::Acknowledge {
                    through_ordinal: cursor.0,
                    through_digest: cursor.1.clone(),
                },
            },
            None,
        )
        .await
        .unwrap()
        .body;
        assert!(matches!(ack, RelayResponseBody::Ok { .. }), "{ack:?}");
        pages += 1;
    }
    stop.store(true, std::sync::atomic::Ordering::Relaxed);
    writer.await.unwrap();

    assert!(pages > 1, "catch-up did not require multiple pages");
}

/// Recording throughput during a full catch-up, measured with the page
/// read inside and outside the relay lock so both policies are timed in
/// one process. Run with
/// `cargo test --lib
/// worker_runtime::relay_tests::catch_up_recording_throughput
/// -- --ignored --nocapture`.
#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
#[ignore = "timing measurement, not a behavior assertion"]
async fn catch_up_recording_throughput() {
    const HISTORY_EVENTS: usize = 200;

    async fn catch_up(defer_page_reads: bool) -> (u64, std::time::Duration, usize) {
        let temp = tempfile::tempdir().unwrap();
        let durable = paged_relay_history(temp.path(), HISTORY_EVENTS);
        let frontier = durable.latest_ordinal();
        let genesis = RELAY_EVENT_GENESIS_DIGEST.to_owned();
        let relay = Arc::new(RelayCell::new(durable));
        let recorder = LiveRecorder::start(relay.clone());

        let started = std::time::Instant::now();
        let mut cursor = (0_u64, genesis);
        let mut pages = 0_usize;
        while cursor.0 < frontier {
            let envelope = RelayRequestEnvelope {
                request_id: format!("page-{pages}"),
                protocol_version: RELAY_PROTOCOL_VERSION,
                request: RelayRequest::Attach {
                    after_ordinal: cursor.0,
                    after_digest: cursor.1.clone(),
                    known_state_digest: None,
                },
            };
            let body = if defer_page_reads {
                unix::handle_request(&relay, envelope, None)
                    .await
                    .unwrap()
                    .body
            } else {
                // The coupled policy: the whole read runs under the lock.
                relay.write(move |relay| relay.handle(envelope).body).await
            };
            let RelayResponseBody::Ok {
                payload:
                    RelayResponsePayload::Attached {
                        through_ordinal,
                        through_digest,
                        ..
                    },
            } = body
            else {
                panic!("catch-up page {pages} (defer={defer_page_reads}) failed: {body:?}");
            };
            cursor = (through_ordinal, through_digest);
            pages += 1;
        }
        let elapsed = started.elapsed();
        let (recorded, _) = recorder.stop().await;
        (recorded, elapsed, pages)
    }

    for round in 0..2 {
        let (coupled, coupled_elapsed, pages) = catch_up(false).await;
        let (deferred, deferred_elapsed, _) = catch_up(true).await;
        println!(
            "round {round}: {pages} pages | under the lock {coupled} events in \
                 {coupled_elapsed:?} | off the lock {deferred} events in {deferred_elapsed:?}"
        );
    }
}

#[test]
fn relative_paths_are_resolved_before_the_bridge_changes_directory() {
    let mut config = launch_config(".local/share/hel/profiles/session");
    let relative_memory =
        PathBuf::from(".local/share/hel/profiles/session/projects/project/memory");
    config.additional_directories.push(relative_memory.clone());
    config.project_memory = Some(ProjectMemoryLaunchConfig {
        history_socket: None,
        project_key: "project".into(),
        root: relative_memory.clone(),
        baseline_root: PathBuf::new(),
        repository_roots: BTreeMap::new(),
        mcp_delivery: ProjectMemoryMcpDelivery::Acp,
    });
    resolve_relative_harness_home(&mut config, Path::new("/home/ubuntu"));
    assert_eq!(
        config.environment["CODEX_HOME"],
        "/home/ubuntu/.local/share/hel/profiles/session"
    );
    assert_eq!(
        config.additional_directories,
        [PathBuf::from(
            "/home/ubuntu/.local/share/hel/profiles/session/projects/project/memory"
        )]
    );
    assert_eq!(
        resolve_relative_worker_root(
            ".local/share/hel/workers/session".into(),
            Path::new("/home/ubuntu"),
        ),
        Path::new("/home/ubuntu/.local/share/hel/workers/session")
    );
}

#[test]
fn reviewer_workspace_roots_exclude_the_primary_project_memory_replica() {
    let workspace = PathBuf::from("/workspace/api");
    let memory_root = PathBuf::from("/profile/projects/session/memory");
    let mut config = launch_config("/profile");
    config.additional_directories = vec![workspace.clone(), memory_root.clone()];
    config.project_memory = Some(ProjectMemoryLaunchConfig {
        history_socket: None,
        project_key: "project".into(),
        root: memory_root,
        baseline_root: PathBuf::new(),
        repository_roots: BTreeMap::new(),
        mcp_delivery: ProjectMemoryMcpDelivery::Acp,
    });

    assert_eq!(reviewer_workspace_directories(&config), [workspace]);
}

#[test]
fn acp_workspace_roots_add_the_memory_replica_outside_controller_attachments() {
    let workspace = PathBuf::from("/workspace/api");
    let memory_root = PathBuf::from("/profile/projects/session/memory");

    for harness in [HarnessKind::Codex, HarnessKind::Kimi, HarnessKind::Grok] {
        let mut config = launch_config("/profile");
        config.harness = harness;
        config.additional_directories = vec![workspace.clone()];
        config.project_memory = Some(ProjectMemoryLaunchConfig {
            history_socket: None,
            project_key: "project".into(),
            root: memory_root.clone(),
            baseline_root: PathBuf::new(),
            repository_roots: BTreeMap::new(),
            mcp_delivery: ProjectMemoryMcpDelivery::Acp,
        });

        assert_eq!(
            acp_additional_directories(&config),
            [workspace.clone(), memory_root.clone()],
            "{harness:?} receives its replica only in the ACP workspace roots"
        );
    }

    for harness in [HarnessKind::Claude, HarnessKind::Muse] {
        let mut config = launch_config("/profile");
        config.harness = harness;
        config.project_memory = Some(ProjectMemoryLaunchConfig {
            history_socket: None,
            project_key: "project".into(),
            root: memory_root.clone(),
            baseline_root: PathBuf::new(),
            repository_roots: BTreeMap::new(),
            mcp_delivery: ProjectMemoryMcpDelivery::Acp,
        });
        assert!(acp_additional_directories(&config).is_empty());
    }
}

#[test]
fn a_borrowed_childs_preserved_owner_roots_reach_the_sandbox_but_not_review_discovery() {
    let owner = PathBuf::from("/workspace/owner");
    let workspace = PathBuf::from("/workspace/api");
    let cwd = PathBuf::from("/workspace/owner/crates/foo");
    let tool_cache = PathBuf::from("/cache/tools");
    for harness in [HarnessKind::Codex, HarnessKind::Claude, HarnessKind::Muse] {
        let mut config = launch_config("/profile");
        config.harness = harness;
        config.cwd = cwd.clone();
        config.additional_directories = vec![workspace.clone()];
        // The working directory and a root already attached are not repeated.
        config.writable_directories = vec![owner.clone(), cwd.clone(), workspace.clone()];

        let expected = if harness == HarnessKind::Muse {
            vec![workspace.clone()]
        } else {
            vec![workspace.clone(), owner.clone()]
        };
        assert_eq!(acp_additional_directories(&config), expected, "{harness:?}");
        assert_eq!(
            reviewer_workspace_directories(&config),
            std::slice::from_ref(&workspace),
            "{harness:?} reviews only the repositories it was launched with"
        );

        // The harness sandbox profile starts from the same list as the ACP
        // launch, tool caches included.
        let environment = BTreeMap::from([(
            "MJ_TOOL_CACHE_DIR".to_owned(),
            tool_cache.display().to_string(),
        )]);
        let mut with_cache = expected;
        if harness != HarnessKind::Muse {
            with_cache.push(tool_cache.clone());
        }
        assert_eq!(
            acp_session_directories(&config, &environment),
            with_cache,
            "{harness:?}"
        );
    }
}

#[test]
fn the_harness_sandbox_takes_its_directories_from_the_launch_environment() {
    let mut config = launch_config("/profile");
    config.harness = HarnessKind::Codex;
    // The configuration still names a tool cache that the launch removed as
    // excluded; the sandbox must not grant it back.
    config
        .environment
        .insert("MJ_TOOL_CACHE_DIR".into(), "/cache/excluded".into());
    config.excluded_environment.push("MJ_TOOL_CACHE_DIR".into());
    let launch_environment =
        BTreeMap::from([("MJ_NX_HOME_DIR".to_owned(), "/cache/nx".to_owned())]);

    assert_eq!(
        unix::harness_sandbox(&config, &launch_environment).directories,
        [PathBuf::from("/cache/nx")]
    );
}

// Hard-won: #1305: one file over 100 KiB blocked every memory snapshot and checkpoint.
#[test]
fn project_memory_connection_requests_round_trip_replica_and_baseline() {
    let directory = tempfile::tempdir().unwrap();
    let large_memory = "hourly CI check\n".repeat(220_000);
    let memory = ProjectMemoryLaunchConfig {
        history_socket: None,
        project_key: "project".into(),
        root: directory.path().join("replica"),
        baseline_root: directory.path().join("baseline"),
        repository_roots: BTreeMap::new(),
        mcp_delivery: ProjectMemoryMcpDelivery::Acp,
    };
    let baseline = mj_core::project_memory::ProjectMemoryStore::new(&memory.baseline_root);
    baseline
        .install_snapshot(&mj_core::project_memory::ProjectMemorySnapshot {
            files: BTreeMap::from([
                ("/MEMORY.md".into(), "base".into()),
                ("/baseline-only.md".into(), "keep baseline".into()),
            ]),
        })
        .unwrap();
    let replica = mj_core::project_memory::ProjectMemoryStore::new(&memory.root);
    replica
        .install_snapshot(&mj_core::project_memory::ProjectMemorySnapshot {
            files: BTreeMap::from([
                ("/MEMORY.md".into(), large_memory.clone()),
                ("/replica-only.md".into(), "keep replica".into()),
            ]),
        })
        .unwrap();

    let payload =
        unix::apply_project_memory_request(&memory, &RelayRequest::ProjectMemorySnapshot).unwrap();
    let RelayResponsePayload::ProjectMemorySnapshot {
        baseline: captured_baseline,
        replica: captured_replica,
    } = payload
    else {
        panic!("unexpected project-memory payload")
    };
    assert!(matches!(
        &captured_baseline,
        mj_core::relay::ProjectMemoryWireTree::Gzip { .. }
    ));
    assert!(matches!(
        &captured_replica,
        mj_core::relay::ProjectMemoryWireTree::Gzip { .. }
    ));
    assert_eq!(
        captured_baseline.decode().unwrap().files["/MEMORY.md"],
        "base"
    );
    assert_eq!(
        captured_replica.decode().unwrap().files["/MEMORY.md"],
        large_memory
    );

    unix::apply_project_memory_request(
        &memory,
        &RelayRequest::InstallProjectMemorySnapshot {
            snapshot: mj_core::relay::ProjectMemoryWireTree::Plain(
                mj_core::project_memory::ProjectMemorySnapshot {
                    files: BTreeMap::from([("/MEMORY.md".into(), large_memory.clone())]),
                },
            ),
        },
    )
    .unwrap();
    let installed_baseline = baseline.snapshot().unwrap();
    let installed_replica = replica.snapshot().unwrap();
    assert_eq!(installed_baseline.files["/MEMORY.md"], large_memory);
    assert_eq!(
        installed_baseline.files["/baseline-only.md"],
        "keep baseline"
    );
    assert_eq!(installed_replica.files["/MEMORY.md"], large_memory);
    assert_eq!(installed_replica.files["/replica-only.md"], "keep replica");
}

// Hard-won: #1305: the document cap also prevented installing large merged files.
#[test]
fn project_memory_replace_deletes_files_omitted_from_tree_in_replica_and_baseline() {
    let directory = tempfile::tempdir().unwrap();
    let memory = ProjectMemoryLaunchConfig {
        history_socket: None,
        project_key: "project".into(),
        root: directory.path().join("replica"),
        baseline_root: directory.path().join("baseline"),
        repository_roots: BTreeMap::new(),
        mcp_delivery: ProjectMemoryMcpDelivery::Acp,
    };
    let baseline = mj_core::project_memory::ProjectMemoryStore::new(&memory.baseline_root);
    baseline
        .install_snapshot(&mj_core::project_memory::ProjectMemorySnapshot {
            files: BTreeMap::from([
                ("/MEMORY.md".into(), "baseline memory".into()),
                ("/old-baseline.md".into(), "remove".into()),
            ]),
        })
        .unwrap();
    let replica = mj_core::project_memory::ProjectMemoryStore::new(&memory.root);
    replica
        .install_snapshot(&mj_core::project_memory::ProjectMemorySnapshot {
            files: BTreeMap::from([
                ("/MEMORY.md".into(), "replica memory".into()),
                ("/old-replica.md".into(), "remove".into()),
            ]),
        })
        .unwrap();
    let expected_replica = replica.snapshot().unwrap().version();
    let tree = mj_core::project_memory::ProjectMemorySnapshot {
        files: BTreeMap::from([("/MEMORY.md".into(), "reconciled\n".repeat(320_000))]),
    };

    let payload = unix::apply_project_memory_request(
        &memory,
        &RelayRequest::ReplaceProjectMemoryTree {
            expected_replica,
            tree: mj_core::relay::ProjectMemoryWireTree::encode(
                tree.clone(),
                mj_core::relay::RELAY_PROTOCOL_VERSION,
            )
            .unwrap(),
        },
    )
    .unwrap();

    assert!(matches!(
        payload,
        RelayResponsePayload::ProjectMemoryTreeReplaced {
            outcome: mj_core::project_memory::ReplicaReplaceOutcome::Replaced,
        }
    ));
    assert_eq!(replica.snapshot().unwrap(), tree);
    assert_eq!(baseline.snapshot().unwrap(), tree);
}

#[test]
fn project_memory_replace_refuses_a_changed_replica_without_writing_either_tree() {
    let directory = tempfile::tempdir().unwrap();
    let memory = ProjectMemoryLaunchConfig {
        history_socket: None,
        project_key: "project".into(),
        root: directory.path().join("replica"),
        baseline_root: directory.path().join("baseline"),
        repository_roots: BTreeMap::new(),
        mcp_delivery: ProjectMemoryMcpDelivery::Acp,
    };
    let baseline = mj_core::project_memory::ProjectMemoryStore::new(&memory.baseline_root);
    baseline
        .install_snapshot(&mj_core::project_memory::ProjectMemorySnapshot {
            files: BTreeMap::from([("/MEMORY.md".into(), "baseline".into())]),
        })
        .unwrap();
    let replica = mj_core::project_memory::ProjectMemoryStore::new(&memory.root);
    replica
        .install_snapshot(&mj_core::project_memory::ProjectMemorySnapshot {
            files: BTreeMap::from([("/MEMORY.md".into(), "initial replica".into())]),
        })
        .unwrap();
    let expected_replica = replica.snapshot().unwrap().version();
    let baseline_before = baseline.snapshot().unwrap();
    replica
        .install_snapshot(&mj_core::project_memory::ProjectMemorySnapshot {
            files: BTreeMap::from([("/concurrent.md".into(), "external edit".into())]),
        })
        .unwrap();
    let replica_after_concurrent_edit = replica.snapshot().unwrap();
    let tree = mj_core::project_memory::ProjectMemorySnapshot {
        files: BTreeMap::from([("/MEMORY.md".into(), "reconciled".into())]),
    };

    let payload = unix::apply_project_memory_request(
        &memory,
        &RelayRequest::ReplaceProjectMemoryTree {
            expected_replica,
            tree: mj_core::relay::ProjectMemoryWireTree::Plain(tree),
        },
    )
    .unwrap();

    assert!(matches!(
        payload,
        RelayResponsePayload::ProjectMemoryTreeReplaced {
            outcome: mj_core::project_memory::ReplicaReplaceOutcome::ReplicaChanged,
        }
    ));
    assert_eq!(replica.snapshot().unwrap(), replica_after_concurrent_edit);
    assert_eq!(baseline.snapshot().unwrap(), baseline_before);
}

// Hard-won: #1500: a complete project-memory tree exceeded the single relay frame limit.
#[tokio::test]
async fn project_memory_transfer_pages_large_trees_and_commits_complete_uploads() {
    use base64::Engine as _;
    use mj_core::relay::{
        ProjectMemoryTransferAction as Action, ProjectMemoryTransferResult as ResultKind,
        ProjectMemoryUploadKind as UploadKind,
    };

    let directory = tempfile::tempdir().unwrap();
    let large_baseline = incompressible_memory_text(10 * 1024 * 1024);
    let large_replica = incompressible_memory_text(10 * 1024 * 1024);
    let large_upload = incompressible_memory_text(10 * 1024 * 1024);
    let memory = ProjectMemoryLaunchConfig {
        history_socket: None,
        project_key: "project".into(),
        root: directory.path().join("replica"),
        baseline_root: directory.path().join("baseline"),
        repository_roots: BTreeMap::new(),
        mcp_delivery: ProjectMemoryMcpDelivery::Acp,
    };
    let baseline_store = mj_core::project_memory::ProjectMemoryStore::new(&memory.baseline_root);
    let baseline_tree = mj_core::project_memory::ProjectMemorySnapshot {
        files: BTreeMap::from([
            ("/baseline-only.md".into(), "baseline".into()),
            ("/large.md".into(), large_baseline),
        ]),
    };
    baseline_store.install_snapshot(&baseline_tree).unwrap();
    let replica_store = mj_core::project_memory::ProjectMemoryStore::new(&memory.root);
    let replica_tree = mj_core::project_memory::ProjectMemorySnapshot {
        files: BTreeMap::from([
            ("/large.md".into(), large_replica),
            ("/replica-only.md".into(), "replica".into()),
        ]),
    };
    replica_store.install_snapshot(&replica_tree).unwrap();
    let encoded_snapshot = mj_core::relay::ProjectMemoryWireSnapshot::encode(
        baseline_tree.clone(),
        replica_tree.clone(),
        RELAY_PROTOCOL_VERSION,
    )
    .unwrap();
    assert!(encoded_snapshot.len() > mj_core::relay::MAX_FRAME_BYTES);

    let upload_tree = mj_core::project_memory::ProjectMemorySnapshot {
        files: BTreeMap::from([("/large-upload.md".into(), large_upload)]),
    };
    let encoded_upload = serde_json::to_vec(
        &mj_core::relay::ProjectMemoryWireTree::encode(upload_tree.clone(), RELAY_PROTOCOL_VERSION)
            .unwrap(),
    )
    .unwrap();
    assert!(encoded_upload.len() > mj_core::relay::MAX_FRAME_BYTES);

    let relay = Arc::new(RelayCell::new(
        DurableRelay::open(directory.path().join("relay"), SESSION_ID, "test").unwrap(),
    ));
    let endpoint = unix::ProjectMemoryEndpoint::new(Some(memory.clone()));
    let (client, server_task) = project_memory_socket(relay.clone(), endpoint.clone());
    let (reader, mut writer) = client.into_split();
    let mut lines = BufReader::new(reader).lines();
    let mut sequence = 0_u64;

    let response = next_project_memory_transfer_exchange(
        &mut lines,
        &mut writer,
        &mut sequence,
        Action::BeginSnapshot,
    )
    .await;
    let (transfer_id, total_bytes) = match response.body {
        RelayResponseBody::Ok {
            payload:
                RelayResponsePayload::ProjectMemoryTransfer {
                    result:
                        ResultKind::SnapshotStarted {
                            transfer_id,
                            total_bytes,
                        },
                },
        } => (transfer_id, total_bytes),
        body => panic!("project-memory snapshot did not start: {body:?}"),
    };
    assert_eq!(
        usize::try_from(total_bytes).unwrap(),
        encoded_snapshot.len()
    );

    // A second socket cannot consume another connection's immutable transfer.
    let (other_client, other_task) = project_memory_socket(relay.clone(), endpoint.clone());
    let (other_reader, mut other_writer) = other_client.into_split();
    let mut other_lines = BufReader::new(other_reader).lines();
    let other_response = project_memory_transfer_exchange(
        &mut other_lines,
        &mut other_writer,
        "other-connection",
        Action::ReadSnapshotPage {
            transfer_id,
            offset: 0,
        },
    )
    .await;
    assert!(matches!(
        other_response.body,
        RelayResponseBody::Error { .. }
    ));
    drop(other_writer);
    drop(other_lines);
    other_task.await.unwrap().unwrap();

    // Mutation after BeginSnapshot cannot change any later page in the frozen pair.
    baseline_store
        .install_snapshot(&mj_core::project_memory::ProjectMemorySnapshot {
            files: BTreeMap::from([("/changed-after-capture.md".into(), "baseline".into())]),
        })
        .unwrap();
    replica_store
        .install_snapshot(&mj_core::project_memory::ProjectMemorySnapshot {
            files: BTreeMap::from([("/changed-after-capture.md".into(), "replica".into())]),
        })
        .unwrap();
    let mut received_snapshot = Vec::new();
    let mut offset = 0_u64;
    let mut first_page = true;
    loop {
        let action = Action::ReadSnapshotPage {
            transfer_id,
            offset,
        };
        let response = if first_page {
            first_page = false;
            let escaped_long_id = format!("long-{}", "\"".repeat(220));
            project_memory_transfer_exchange(&mut lines, &mut writer, &escaped_long_id, action)
                .await
        } else {
            next_project_memory_transfer_exchange(&mut lines, &mut writer, &mut sequence, action)
                .await
        };
        let (next_offset, complete, chunk) = match response.body {
            RelayResponseBody::Ok {
                payload:
                    RelayResponsePayload::ProjectMemoryTransfer {
                        result:
                            ResultKind::SnapshotPage {
                                transfer_id: response_id,
                                offset: response_offset,
                                next_offset,
                                complete,
                                chunk,
                            },
                    },
            } => {
                assert_eq!(response_id, transfer_id);
                assert_eq!(response_offset, offset);
                (next_offset, complete, chunk)
            }
            body => panic!("project-memory snapshot page failed: {body:?}"),
        };
        received_snapshot.extend_from_slice(
            &base64::engine::general_purpose::STANDARD
                .decode(chunk)
                .unwrap(),
        );
        assert!(next_offset > offset);
        offset = next_offset;
        if complete {
            break;
        }
    }
    assert_eq!(offset, total_bytes);
    assert_eq!(received_snapshot, encoded_snapshot);
    assert_eq!(
        mj_core::relay::ProjectMemoryWireSnapshot::decode(&received_snapshot).unwrap(),
        (baseline_tree, replica_tree)
    );

    let installed = upload_project_memory_bytes(
        &mut lines,
        &mut writer,
        &mut sequence,
        &encoded_upload,
        UploadKind::InstallSnapshot,
    )
    .await;
    assert!(matches!(
        installed,
        RelayResponsePayload::ProjectMemoryTransfer {
            result: ResultKind::Installed,
        }
    ));
    assert_eq!(
        baseline_store.snapshot().unwrap().files["/large-upload.md"],
        upload_tree.files["/large-upload.md"]
    );
    assert_eq!(
        replica_store.snapshot().unwrap().files["/large-upload.md"],
        upload_tree.files["/large-upload.md"]
    );
    assert!(
        baseline_store
            .snapshot()
            .unwrap()
            .files
            .contains_key("/baseline-only.md")
    );
    assert!(
        replica_store
            .snapshot()
            .unwrap()
            .files
            .contains_key("/replica-only.md")
    );

    let expected_replica = replica_store.snapshot().unwrap().version();
    let replaced = upload_project_memory_bytes(
        &mut lines,
        &mut writer,
        &mut sequence,
        &encoded_upload,
        UploadKind::ReplaceTree {
            expected_replica: expected_replica.clone(),
        },
    )
    .await;
    assert!(matches!(
        replaced,
        RelayResponsePayload::ProjectMemoryTransfer {
            result: ResultKind::Replaced {
                outcome: mj_core::project_memory::ReplicaReplaceOutcome::Replaced,
            },
        }
    ));
    assert_eq!(baseline_store.snapshot().unwrap(), upload_tree);
    assert_eq!(replica_store.snapshot().unwrap(), upload_tree);

    let stale_expected = replica_store.snapshot().unwrap().version();
    let stale_tree = mj_core::project_memory::ProjectMemorySnapshot {
        files: BTreeMap::from([("/must-not-appear.md".into(), "stale upload".into())]),
    };
    let stale_bytes = serde_json::to_vec(
        &mj_core::relay::ProjectMemoryWireTree::encode(stale_tree, RELAY_PROTOCOL_VERSION).unwrap(),
    )
    .unwrap();
    let response = next_project_memory_transfer_exchange(
        &mut lines,
        &mut writer,
        &mut sequence,
        Action::BeginUpload {
            kind: UploadKind::ReplaceTree {
                expected_replica: stale_expected,
            },
            total_bytes: u64::try_from(stale_bytes.len()).unwrap(),
        },
    )
    .await;
    let stale_id = match response.body {
        RelayResponseBody::Ok {
            payload:
                RelayResponsePayload::ProjectMemoryTransfer {
                    result: ResultKind::UploadStarted { transfer_id },
                },
        } => transfer_id,
        body => panic!("stale project-memory upload did not start: {body:?}"),
    };
    let response = next_project_memory_transfer_exchange(
        &mut lines,
        &mut writer,
        &mut sequence,
        Action::AppendUpload {
            transfer_id: stale_id,
            offset: 0,
            chunk: base64::engine::general_purpose::STANDARD.encode(&stale_bytes),
        },
    )
    .await;
    assert!(matches!(response.body, RelayResponseBody::Ok { .. }));
    replica_store
        .install_snapshot(&mj_core::project_memory::ProjectMemorySnapshot {
            files: BTreeMap::from([("/external.md".into(), "concurrent edit".into())]),
        })
        .unwrap();
    let baseline_before_stale_commit = baseline_store.snapshot().unwrap();
    let replica_before_stale_commit = replica_store.snapshot().unwrap();
    let stale_result = next_project_memory_transfer_exchange(
        &mut lines,
        &mut writer,
        &mut sequence,
        Action::CommitUpload {
            transfer_id: stale_id,
        },
    )
    .await;
    assert!(matches!(
        stale_result.body,
        RelayResponseBody::Ok {
            payload: RelayResponsePayload::ProjectMemoryTransfer {
                result: ResultKind::Replaced {
                    outcome: mj_core::project_memory::ReplicaReplaceOutcome::ReplicaChanged,
                },
            },
        }
    ));
    assert_eq!(
        baseline_store.snapshot().unwrap(),
        baseline_before_stale_commit
    );
    assert_eq!(
        replica_store.snapshot().unwrap(),
        replica_before_stale_commit
    );

    let before_abort = replica_store.snapshot().unwrap();
    let response = next_project_memory_transfer_exchange(
        &mut lines,
        &mut writer,
        &mut sequence,
        Action::BeginUpload {
            kind: UploadKind::InstallSnapshot,
            total_bytes: 100,
        },
    )
    .await;
    let abort_id = match response.body {
        RelayResponseBody::Ok {
            payload:
                RelayResponsePayload::ProjectMemoryTransfer {
                    result: ResultKind::UploadStarted { transfer_id },
                },
        } => transfer_id,
        body => panic!("abort-test upload did not start: {body:?}"),
    };
    let response = next_project_memory_transfer_exchange(
        &mut lines,
        &mut writer,
        &mut sequence,
        Action::AppendUpload {
            transfer_id: abort_id,
            offset: 0,
            chunk: base64::engine::general_purpose::STANDARD.encode(b"partial"),
        },
    )
    .await;
    assert!(matches!(response.body, RelayResponseBody::Ok { .. }));
    let response = next_project_memory_transfer_exchange(
        &mut lines,
        &mut writer,
        &mut sequence,
        Action::Abort {
            transfer_id: abort_id,
        },
    )
    .await;
    assert!(matches!(
        response.body,
        RelayResponseBody::Ok {
            payload: RelayResponsePayload::ProjectMemoryTransfer {
                result: ResultKind::Aborted { transfer_id },
            },
        } if transfer_id == abort_id
    ));
    assert_eq!(replica_store.snapshot().unwrap(), before_abort);
    drop(writer);
    drop(lines);
    server_task.await.unwrap().unwrap();
}

// Legacy project-memory method shapes remain available at the current protocol.
#[tokio::test]
async fn protocol_59_worker_serves_legacy_project_memory_methods_and_gates_transfer() {
    let directory = tempfile::tempdir().unwrap();
    let memory = ProjectMemoryLaunchConfig {
        history_socket: None,
        project_key: "project".into(),
        root: directory.path().join("replica"),
        baseline_root: directory.path().join("baseline"),
        repository_roots: BTreeMap::new(),
        mcp_delivery: ProjectMemoryMcpDelivery::Acp,
    };
    let baseline = mj_core::project_memory::ProjectMemoryStore::new(&memory.baseline_root);
    baseline
        .install_snapshot(&mj_core::project_memory::ProjectMemorySnapshot {
            files: BTreeMap::from([("/MEMORY.md".into(), "legacy baseline".into())]),
        })
        .unwrap();
    let replica = mj_core::project_memory::ProjectMemoryStore::new(&memory.root);
    replica
        .install_snapshot(&mj_core::project_memory::ProjectMemorySnapshot {
            files: BTreeMap::from([("/MEMORY.md".into(), "legacy replica".into())]),
        })
        .unwrap();
    let relay = Arc::new(RelayCell::new(
        DurableRelay::open(directory.path().join("relay"), SESSION_ID, "test").unwrap(),
    ));
    let endpoint = unix::ProjectMemoryEndpoint::new(Some(memory));
    let (client, server_task) = project_memory_socket(relay, endpoint);
    let (reader, mut writer) = client.into_split();
    let mut lines = BufReader::new(reader).lines();

    let legacy_request = RelayRequestEnvelope {
        request_id: "legacy-memory-snapshot".into(),
        protocol_version: RELAY_PROTOCOL_VERSION,
        request: RelayRequest::ProjectMemorySnapshot,
    };
    let mut bytes = serde_json::to_vec(&legacy_request).unwrap();
    bytes.push(b'\n');
    writer.write_all(&bytes).await.unwrap();
    let response: RelayResponseEnvelope =
        serde_json::from_str(&lines.next_line().await.unwrap().unwrap()).unwrap();
    assert_eq!(response.protocol_version, RELAY_PROTOCOL_VERSION);
    assert!(matches!(
        response.body,
        RelayResponseBody::Ok {
            payload: RelayResponsePayload::ProjectMemorySnapshot { .. }
        }
    ));

    let unsupported = project_memory_transfer_exchange_at(
        &mut lines,
        &mut writer,
        "transfer-at-protocol-58",
        mj_core::relay::RELAY_CHANGE_WAIT_PROTOCOL,
        mj_core::relay::ProjectMemoryTransferAction::BeginSnapshot,
    )
    .await;
    assert!(matches!(
        unsupported.body,
        RelayResponseBody::Error {
            error: RelayProtocolError {
                code: RelayErrorCode::IncompatibleProtocol,
                ..
            }
        }
    ));
    drop(writer);
    drop(lines);
    server_task.await.unwrap().unwrap();
}

// A disconnected upload must not publish a partial tree or leak transfer state.
#[tokio::test]
async fn project_memory_partial_upload_is_discarded_with_its_connection() {
    use base64::Engine as _;
    use mj_core::relay::{
        ProjectMemoryTransferAction as Action, ProjectMemoryTransferResult as ResultKind,
        ProjectMemoryUploadKind as UploadKind,
    };

    let directory = tempfile::tempdir().unwrap();
    let memory = ProjectMemoryLaunchConfig {
        history_socket: None,
        project_key: "project".into(),
        root: directory.path().join("replica"),
        baseline_root: directory.path().join("baseline"),
        repository_roots: BTreeMap::new(),
        mcp_delivery: ProjectMemoryMcpDelivery::Acp,
    };
    let baseline = mj_core::project_memory::ProjectMemoryStore::new(&memory.baseline_root);
    let replica = mj_core::project_memory::ProjectMemoryStore::new(&memory.root);
    let initial = mj_core::project_memory::ProjectMemorySnapshot {
        files: BTreeMap::from([("/MEMORY.md".into(), "initial".into())]),
    };
    baseline.install_snapshot(&initial).unwrap();
    replica.install_snapshot(&initial).unwrap();
    let relay = Arc::new(RelayCell::new(
        DurableRelay::open(directory.path().join("relay"), SESSION_ID, "test").unwrap(),
    ));
    let endpoint = unix::ProjectMemoryEndpoint::new(Some(memory));

    let (client, disconnected_server) = project_memory_socket(relay.clone(), endpoint.clone());
    let (reader, mut writer) = client.into_split();
    let mut lines = BufReader::new(reader).lines();
    let mut sequence = 0_u64;
    let started = next_project_memory_transfer_exchange(
        &mut lines,
        &mut writer,
        &mut sequence,
        Action::BeginUpload {
            kind: UploadKind::ReplaceTree {
                expected_replica: initial.version(),
            },
            total_bytes: 100,
        },
    )
    .await;
    let transfer_id = match started.body {
        RelayResponseBody::Ok {
            payload:
                RelayResponsePayload::ProjectMemoryTransfer {
                    result: ResultKind::UploadStarted { transfer_id },
                },
        } => transfer_id,
        body => panic!("partial project-memory upload did not start: {body:?}"),
    };
    let incomplete_commit = next_project_memory_transfer_exchange(
        &mut lines,
        &mut writer,
        &mut sequence,
        Action::CommitUpload { transfer_id },
    )
    .await;
    assert!(matches!(
        incomplete_commit.body,
        RelayResponseBody::Error { .. }
    ));
    let wrong_offset = next_project_memory_transfer_exchange(
        &mut lines,
        &mut writer,
        &mut sequence,
        Action::AppendUpload {
            transfer_id,
            offset: 1,
            chunk: base64::engine::general_purpose::STANDARD.encode(b"partial tree"),
        },
    )
    .await;
    assert!(matches!(wrong_offset.body, RelayResponseBody::Error { .. }));
    let appended = next_project_memory_transfer_exchange(
        &mut lines,
        &mut writer,
        &mut sequence,
        Action::AppendUpload {
            transfer_id,
            offset: 0,
            chunk: base64::engine::general_purpose::STANDARD.encode(b"partial tree"),
        },
    )
    .await;
    assert!(matches!(appended.body, RelayResponseBody::Ok { .. }));
    drop(writer);
    drop(lines);
    disconnected_server.await.unwrap().unwrap();
    assert_eq!(baseline.snapshot().unwrap(), initial);
    assert_eq!(replica.snapshot().unwrap(), initial);

    // A new connection cannot finish or abort the former connection's upload.
    let (client, next_server) = project_memory_socket(relay, endpoint);
    let (reader, mut writer) = client.into_split();
    let mut lines = BufReader::new(reader).lines();
    let result = next_project_memory_transfer_exchange(
        &mut lines,
        &mut writer,
        &mut sequence,
        Action::CommitUpload { transfer_id },
    )
    .await;
    assert!(matches!(result.body, RelayResponseBody::Error { .. }));
    let started = next_project_memory_transfer_exchange(
        &mut lines,
        &mut writer,
        &mut sequence,
        Action::BeginSnapshot,
    )
    .await;
    let snapshot_id = match started.body {
        RelayResponseBody::Ok {
            payload:
                RelayResponsePayload::ProjectMemoryTransfer {
                    result: ResultKind::SnapshotStarted { transfer_id, .. },
                },
        } => transfer_id,
        body => panic!("new connection could not start a fresh transfer: {body:?}"),
    };
    let aborted = next_project_memory_transfer_exchange(
        &mut lines,
        &mut writer,
        &mut sequence,
        Action::Abort {
            transfer_id: snapshot_id,
        },
    )
    .await;
    assert!(matches!(aborted.body, RelayResponseBody::Ok { .. }));
    drop(writer);
    drop(lines);
    next_server.await.unwrap().unwrap();
}

#[tokio::test]
async fn abandoned_project_memory_requests_do_not_overlap_blocking_io() {
    let gate = Arc::new(tokio::sync::Semaphore::new(1));
    let (first_started_tx, first_started_rx) = tokio::sync::oneshot::channel();
    let (release_first_tx, release_first_rx) = std::sync::mpsc::channel();
    let first_gate = gate.clone();
    let first = mj_core::runtime::spawn(async move {
        unix::run_serialized_project_memory_io(
            &first_gate,
            &tokio_util::sync::CancellationToken::new(),
            false,
            move || {
                first_started_tx.send(()).unwrap();
                release_first_rx.recv().unwrap();
                Ok(())
            },
        )
        .await
    });
    first_started_rx.await.unwrap();

    // Model a controller dropping its request future after its transport
    // timeout. The blocking operation survives that cancellation.
    first.abort();
    let (second_started_tx, second_started_rx) = tokio::sync::oneshot::channel();
    let second_gate = gate.clone();
    let second = mj_core::runtime::spawn(async move {
        unix::run_serialized_project_memory_io(
            &second_gate,
            &tokio_util::sync::CancellationToken::new(),
            false,
            move || {
                second_started_tx.send(()).unwrap();
                Ok(())
            },
        )
        .await
    });
    let mut second_started_rx = std::pin::pin!(second_started_rx);
    assert!(
        tokio::time::timeout(
            std::time::Duration::from_millis(100),
            &mut second_started_rx,
        )
        .await
        .is_err(),
        "abandoning a request released its in-flight filesystem permit"
    );

    release_first_tx.send(()).unwrap();
    tokio::time::timeout(std::time::Duration::from_secs(1), &mut second_started_rx)
        .await
        .expect("the queued request did not start after prior I/O completed")
        .unwrap();
    second.await.unwrap().unwrap().unwrap().unwrap();
}

#[tokio::test]
async fn large_photo_transfer_is_verified_without_journaling_image_bytes() {
    use base64::Engine as _;
    use mj_core::attachment::{AttachmentRef, MAX_IMAGE_BYTES};
    let temp = tempfile::tempdir().unwrap();
    let relay_root = temp.path().join("relay");
    let relay = Arc::new(RelayCell::new(
        DurableRelay::open(&relay_root, SESSION_ID, "1.0.0").unwrap(),
    ));
    let (wake_tx, _wake_rx) = mpsc::channel(1);
    let (server, client) = tokio::net::UnixStream::pair().unwrap();
    let server_task = mj_core::runtime::spawn(unix::serve_client(
        server,
        relay.clone(),
        wake_tx,
        test_credentials(),
        None,
        fatal_reports().0,
    ));
    let (reader, mut writer) = client.into_split();
    let mut lines = BufReader::new(reader).lines();
    let mut bytes = b"\x89PNG\r\n\x1a\n".to_vec();
    bytes.resize(MAX_IMAGE_BYTES, 29);
    let reference = AttachmentRef::new(&bytes, "image/png".into(), 1024, 768).unwrap();
    for protocol_version in [7, RELAY_PROTOCOL_VERSION, RELAY_PROTOCOL_VERSION] {
        let request = RelayRequestEnvelope {
            request_id: "upload-photo".into(),
            protocol_version,
            request: RelayRequest::InstallAttachment {
                reference: reference.clone(),
                data: base64::engine::general_purpose::STANDARD.encode(&bytes),
            },
        };
        let mut encoded = serde_json::to_vec(&request).unwrap();
        encoded.push(b'\n');
        writer.write_all(&encoded).await.unwrap();
        let response: RelayResponseEnvelope =
            serde_json::from_str(&lines.next_line().await.unwrap().unwrap()).unwrap();
        if protocol_version < 8 {
            assert!(matches!(response.body, RelayResponseBody::Error { .. }));
        } else {
            assert!(matches!(
                response.body,
                RelayResponseBody::Ok {
                    payload: RelayResponsePayload::AttachmentInstalled
                }
            ));
        }
    }
    let request = RelayRequestEnvelope {
        request_id: "read-photo".into(),
        protocol_version: RELAY_PROTOCOL_VERSION,
        request: RelayRequest::ReadAttachment {
            reference: reference.clone(),
        },
    };
    let mut encoded = serde_json::to_vec(&request).unwrap();
    encoded.push(b'\n');
    writer.write_all(&encoded).await.unwrap();
    let response: RelayResponseEnvelope =
        serde_json::from_str(&lines.next_line().await.unwrap().unwrap()).unwrap();
    let RelayResponseBody::Ok {
        payload: RelayResponsePayload::AttachmentData { data },
    } = response.body
    else {
        panic!("image read failed")
    };
    assert_eq!(
        base64::engine::general_purpose::STANDARD
            .decode(data)
            .unwrap(),
        bytes
    );
    assert_eq!(relay.read(move |relay| relay.latest_ordinal()).await, 0);
    assert_eq!(
        std::fs::metadata(relay_root.join("attachments").join(reference.sha256))
            .unwrap()
            .len(),
        MAX_IMAGE_BYTES as u64
    );
    drop(writer);
    drop(lines);
    tokio::time::timeout(std::time::Duration::from_secs(5), server_task)
        .await
        .unwrap()
        .unwrap()
        .unwrap();
}

#[tokio::test(start_paused = true)]
async fn capacity_retry_dispatches_without_a_controller_after_the_deadline() {
    let temp = tempfile::tempdir().unwrap();
    let mut state = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    state.set_background_work_policy(crate::relay::BackgroundWorkPolicy::AirTasks);
    state.set_turn_verdict_harness(HarnessKind::Codex);
    state
        .record_observation(RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    submit(&mut state, "capacity-original", prompt("work"));
    assert_eq!(
        state.claim_pending_commands(true).unwrap()[0].command_id,
        "capacity-original"
    );
    state
        .record_session_update(
            serde_json::from_value(serde_json::json!({
                "sessionUpdate": "agent_message_chunk",
                "content": { "type": "text", "text": "Provider temporarily unavailable" }
            }))
            .unwrap(),
        )
        .unwrap();
    state
        .record_command_completed(
            "capacity-original",
            crate::relay::RelayCommandOutcome::Prompt {
                work_facts: None,
                diagnostic: None,
                stop_reason: "error".into(),
                usage: None,
            },
        )
        .unwrap();
    let assessment = state.retry_assessment_identity();
    assert!(state.resolve_retry_assessment(assessment, true).unwrap());
    let retry = state.operational_state().capacity_retry.unwrap();
    let mut facts = state.activity_facts();
    facts.capacity_retry_armed = false;
    assert!(mj_core::activity::is_quiet(&facts), "{facts:?}");
    let configured_ordinal = state.latest_ordinal();
    let relay = Arc::new(RelayCell::new(state));
    let (event_tx, event_rx) = runtime_event_channel();
    let (_wake_tx, wake_rx) = mpsc::channel(1);
    let (command_tx, mut command_rx) = mpsc::channel(4);
    let coordinator = mj_core::runtime::spawn(run_relay_coordinator(
        relay.clone(),
        event_rx,
        wake_rx,
        command_tx,
    ));
    event_tx
        .send(RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    let configured_deadline = std::time::Instant::now() + std::time::Duration::from_secs(5);
    while relay
        .read(move |relay| relay.latest_ordinal() <= configured_ordinal)
        .await
    {
        assert!(
            std::time::Instant::now() < configured_deadline,
            "the relay coordinator did not configure the resumed session"
        );
        tokio::task::yield_now().await;
    }
    // No controller wake or connected frontend is needed to drive the timer.
    tokio::time::advance(std::time::Duration::from_secs(59)).await;
    tokio::task::yield_now().await;
    assert!(command_rx.try_recv().is_err());
    tokio::time::advance(std::time::Duration::from_secs(2)).await;
    assert_prompt(
        next_command(&mut command_rx).await,
        &retry.command_id,
        "Continue",
    );
    assert!(command_rx.try_recv().is_err());
    event_tx.send(RuntimeEvent::Stopped).unwrap();
    coordinator.await.unwrap().unwrap();
}

#[tokio::test]
async fn checkpoint_only_daemon_preserves_work_and_seals_without_a_harness() {
    let temp = tempfile::tempdir().unwrap();
    let root = temp.path().join("worker");
    let mut durable = DurableRelay::open(&root, SESSION_ID, "1.0.0").unwrap();
    durable
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "saved-native-session".into(),
            resumed: true,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    submit(&mut durable, "interrupted-turn", prompt("working"));
    durable.claim_pending_commands(true).unwrap();
    let queued_text = "preserved work ".repeat(10_000);
    submit(&mut durable, "queued-prompt", prompt(&queued_text));
    submit(
        &mut durable,
        "queued-model",
        RelayCommand::SetConfig {
            key: "model".into(),
            value: "withdrawn-model".into(),
        },
    );
    let shell_marker = temp.path().join("shell-ran");
    submit(
        &mut durable,
        "queued-shell",
        RelayCommand::RunUserShell {
            command: format!("touch {}", shell_marker.display()),
        },
    );
    drop(durable);
    let mut config = launch_config("profile-that-must-not-be-used");
    config.run_mode = mj_core::worker_launch::WorkerRunMode::CheckpointOnly;
    config.harness_runtime = mj_core::worker_launch::HarnessRuntimePolicy::Managed;
    config.bridge_command = temp.path().join("nonexistent-harness");
    config.cwd = temp.path().to_owned();
    let daemon = mj_core::runtime::spawn(unix::run_daemon(root.clone(), config));
    let stream = tokio::time::timeout(std::time::Duration::from_secs(10), async {
        loop {
            if let Ok(stream) = tokio::net::UnixStream::connect(root.join("control.sock")).await {
                break stream;
            }
            assert!(!daemon.is_finished(), "checkpoint-only startup failed");
            tokio::time::sleep(std::time::Duration::from_millis(10)).await;
        }
    })
    .await
    .unwrap();
    let (reader, mut writer) = stream.into_split();
    let mut reader = BufReader::new(reader);
    async fn request(
        reader: &mut BufReader<tokio::net::unix::OwnedReadHalf>,
        writer: &mut tokio::net::unix::OwnedWriteHalf,
        request: RelayRequest,
    ) -> RelayResponseBody {
        let envelope = RelayRequestEnvelope {
            request_id: "checkpoint-test".into(),
            protocol_version: RELAY_PROTOCOL_VERSION,
            request,
        };
        let mut bytes = serde_json::to_vec(&envelope).unwrap();
        bytes.push(b'\n');
        writer.write_all(&bytes).await.unwrap();
        let mut line = String::new();
        tokio::time::timeout(
            std::time::Duration::from_secs(5),
            reader.read_line(&mut line),
        )
        .await
        .unwrap()
        .unwrap();
        serde_json::from_str::<RelayResponseEnvelope>(&line)
            .unwrap()
            .body
    }
    let state = match request(&mut reader, &mut writer, RelayRequest::Status).await {
        RelayResponseBody::Ok {
            payload: RelayResponsePayload::Status(state),
        } => state,
        body => panic!("{body:?}"),
    };
    assert!(state.checkpoint_only);
    assert_eq!(state.acp_ready, Some(false));
    assert_eq!(
        state.native_session_id.as_deref(),
        Some("saved-native-session")
    );
    assert_eq!(
        state
            .queued_prompts
            .iter()
            .map(|p| p.command_id.as_str())
            .collect::<Vec<_>>(),
        // The interrupted turn is carried as a restart continuation ahead of
        // the work queued behind it.
        [
            "auto-continue-restart-1-interrupted-turn",
            "queued-prompt",
            "queued-model"
        ]
    );
    assert!(matches!(
        request(
            &mut reader,
            &mut writer,
            RelayRequest::Submit {
                command_id: "new-prompt".into(),
                command: prompt("must not run"),
            }
        )
        .await,
        RelayResponseBody::Error { .. }
    ));
    assert!(matches!(
        request(
            &mut reader,
            &mut writer,
            RelayRequest::Submit {
                command_id: "recovery-barrier".into(),
                command: RelayCommand::BeginCheckpoint {
                    reason: None,
                    preserves_uncertain_steering: false
                },
            }
        )
        .await,
        RelayResponseBody::Ok { .. }
    ));
    let state = match request(&mut reader, &mut writer, RelayRequest::Status).await {
        RelayResponseBody::Ok {
            payload: RelayResponsePayload::Status(state),
        } => state,
        body => panic!("{body:?}"),
    };
    let cursor = state.checkpoint_ready.unwrap();
    let mut wrong = cursor.clone();
    wrong.ordinal += 1;
    assert!(matches!(
        request(
            &mut reader,
            &mut writer,
            RelayRequest::Submit {
                command_id: "bad-close".into(),
                command: RelayCommand::Close {
                    barrier_command_id: "recovery-barrier".into(),
                    expected: wrong
                },
            }
        )
        .await,
        RelayResponseBody::Error { .. }
    ));
    assert!(matches!(
        request(
            &mut reader,
            &mut writer,
            RelayRequest::Submit {
                command_id: "recovery-close".into(),
                command: RelayCommand::Close {
                    barrier_command_id: "recovery-barrier".into(),
                    expected: cursor
                },
            }
        )
        .await,
        RelayResponseBody::Ok { .. }
    ));
    let completed = request(
        &mut reader,
        &mut writer,
        RelayRequest::Submit {
            command_id: "recovery-complete".into(),
            command: RelayCommand::CompleteCheckpoint {
                barrier_command_id: "recovery-barrier".into(),
            },
        },
    )
    .await;
    assert!(
        matches!(completed, RelayResponseBody::Ok { .. }),
        "{completed:?}"
    );
    let state = match request(&mut reader, &mut writer, RelayRequest::Status).await {
        RelayResponseBody::Ok {
            payload: RelayResponsePayload::Status(state),
        } => state,
        body => panic!("{body:?}"),
    };
    assert_eq!(state.execution, RelayExecutionState::Closed);
    assert!(!root.join("acp-supervisor.json").exists());
    assert!(!shell_marker.exists());
    writer.shutdown().await.unwrap();
    drop(writer);
    drop(reader);
    daemon.abort();
    assert!(daemon.await.unwrap_err().is_cancelled());
    let reopened = tokio::time::timeout(std::time::Duration::from_secs(5), async {
        loop {
            match DurableRelay::open_for_checkpoint(&root, SESSION_ID, "1.0.0") {
                Ok(relay) => break relay,
                Err(error)
                    if error
                        .chain()
                        .filter_map(|e| e.downcast_ref::<rusqlite::Error>())
                        .any(|e| {
                            matches!(
                                e.sqlite_error_code(),
                                Some(
                                    rusqlite::ErrorCode::DatabaseBusy
                                        | rusqlite::ErrorCode::DatabaseLocked
                                )
                            )
                        }) =>
                {
                    tokio::task::yield_now().await
                }
                Err(error) => panic!("reopen checkpoint relay: {error:#}"),
            }
        }
    })
    .await
    .expect("closed client should release the relay writer");
    assert_eq!(
        reopened.operational_state().execution,
        RelayExecutionState::Closed
    );
    assert_eq!(reopened.operational_state().queued_prompts.len(), 3);
}

#[test]
fn checkpoint_only_restart_releases_an_abandoned_barrier_and_preserves_an_accepted_close() {
    let temp = tempfile::tempdir().unwrap();
    drop(DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap());
    let mut relay = DurableRelay::open_for_checkpoint(temp.path(), SESSION_ID, "1.0.0").unwrap();
    submit(
        &mut relay,
        "abandoned-barrier",
        RelayCommand::BeginCheckpoint {
            reason: None,
            preserves_uncertain_steering: false,
        },
    );
    relay.dispatch_checkpoint_only().unwrap();
    assert!(relay.operational_state().checkpoint_ready.is_some());
    drop(relay);
    let mut relay = DurableRelay::open_for_checkpoint(temp.path(), SESSION_ID, "1.0.0").unwrap();
    assert!(relay.operational_state().checkpoint_ready.is_none());
    submit(
        &mut relay,
        "verified-barrier",
        RelayCommand::BeginCheckpoint {
            reason: None,
            preserves_uncertain_steering: false,
        },
    );
    relay.dispatch_checkpoint_only().unwrap();
    let cursor = relay.operational_state().checkpoint_ready.unwrap();
    submit(
        &mut relay,
        "accepted-close",
        RelayCommand::Close {
            barrier_command_id: "verified-barrier".into(),
            expected: cursor,
        },
    );
    relay.dispatch_checkpoint_only().unwrap();
    assert_eq!(
        relay.operational_state().execution,
        RelayExecutionState::Closing
    );
    drop(relay);
    let mut relay = DurableRelay::open_for_checkpoint(temp.path(), SESSION_ID, "1.0.0").unwrap();
    relay.dispatch_checkpoint_only().unwrap();
    assert_eq!(
        relay.operational_state().execution,
        RelayExecutionState::Closed
    );
    assert_eq!(relay.operational_state().acp_ready, Some(false));
}

// Hard-won: #1257: a test-spawned child can retain the released worker flock until exec.
#[tokio::test]
async fn checkpoint_only_start_refuses_missing_or_corrupt_state_without_starting_a_harness() {
    let temp = tempfile::tempdir().unwrap();
    let root = temp.path().join("worker");
    let mut config = launch_config("unused-profile");
    config.run_mode = mj_core::worker_launch::WorkerRunMode::CheckpointOnly;
    config.cwd = temp.path().to_owned();
    let error = unix::run_daemon(root.clone(), config.clone())
        .await
        .unwrap_err();
    assert!(format!("{error:#}").contains("existing relay state"));
    let state = root.join(mj_core::relay::RELAY_STATE_FILE);
    std::fs::write(&state, b"corrupt state").unwrap();
    let owner = super::WorkerRootOwner::acquire(&root).unwrap();
    let child = super::root_owner::ForkedPreExecChild::start();
    drop(owner);
    let release = child.release_after(std::time::Duration::from_millis(30));
    let owner = super::WorkerRootOwner::acquire(&root).unwrap();
    let error = unix::run_daemon_owned(&owner, config).await.unwrap_err();
    release.join().unwrap();
    assert!(format!("{error:#}").contains("expected value"), "{error:#}");
    assert_eq!(std::fs::read(&state).unwrap(), b"corrupt state");
    assert!(!root.join("control.sock").exists());
    assert!(!root.join("acp-supervisor.json").exists());
    drop(owner);
    std::fs::remove_file(&state).unwrap();
    let database = root.join("relay.db");
    std::fs::write(&database, b"corrupt database").unwrap();
    let mut config = launch_config("unused-profile");
    config.run_mode = mj_core::worker_launch::WorkerRunMode::CheckpointOnly;
    config.cwd = temp.path().to_owned();
    let error = unix::run_daemon(root.clone(), config).await.unwrap_err();
    assert!(!format!("{error:#}").is_empty());
    assert_eq!(std::fs::read(database).unwrap(), b"corrupt database");
    assert!(!root.join("control.sock").exists());
    assert!(!root.join("acp-supervisor.json").exists());
}

// Hard-won: 630dee318: File polling imposed a five-second startup budget on a correct process tree.
#[tokio::test]
async fn acp_supervisor_terminates_descendants_when_parent_input_ends() {
    use std::time::Duration;
    use tokio::io::AsyncReadExt;
    // Own fixture orphans instead of relying on the test host's PID 1 reaper.
    #[cfg(target_os = "linux")]
    mj_core::subprocess::orphans::become_subreaper().unwrap();
    for (broken_output, leader_exits) in [(false, false), (true, false), (false, true)] {
        let root = tempfile::tempdir().unwrap();
        let marker = root.path().join("descendant-writes");
        let ready_path = root.path().join("ready.sock");
        let ready = tokio::net::UnixListener::bind(&ready_path).unwrap();
        struct GroupGuard(std::path::PathBuf);
        impl Drop for GroupGuard {
            fn drop(&mut self) {
                if let Ok(text) = std::fs::read_to_string(&self.0)
                    && let Ok(pid) = text.parse::<i32>()
                {
                    mj_core::subprocess::terminate_process_group(pid, libc::SIGKILL);
                }
            }
        }
        let _group = GroupGuard(root.path().join("descendant-writes.pid"));
        let spec = AcpSupervisorSpec {
            command: "python3".into(),
            args: vec![
                "-c".into(),
                r#"
import os, signal, socket, sys, time
with open(sys.argv[1] + '.pid', 'w') as f: f.write(str(os.getpid()))
read_ready, write_ready = os.pipe()
if os.fork() == 0:
    os.close(read_ready)
    signal.signal(signal.SIGTERM, signal.SIG_IGN)
    with open(sys.argv[1] + '.child-pid', 'w') as f: f.write(str(os.getpid()))
    with open(sys.argv[1], 'a') as f: f.write('x')
    with socket.socket(socket.AF_UNIX) as ready:
        ready.connect(sys.argv[2])
        ready.sendall(b'x')
    os.write(write_ready, b'x')
    os.close(write_ready)
    while True:
        with open(sys.argv[1], 'a') as f: f.write('x')
        time.sleep(.01)
# Do not trigger broken-output cleanup before the child has signalled readiness.
os.close(write_ready)
assert os.read(read_ready, 1) == b'x'
os.close(read_ready)
if sys.argv[3] == 'exit': sys.exit(0)
print('x' * 100000, flush=True)
while True: time.sleep(1)
"#
                .into(),
                marker.to_string_lossy().into_owned(),
                ready_path.to_string_lossy().into_owned(),
                if leader_exits { "exit" } else { "stay" }.into(),
            ],
            environment: BTreeMap::new(),
            excluded_environment: Vec::new(),
            cwd: root.path().to_owned(),
            harness_lease: None,
            node_lease: None,
        };
        let (input, held) = tokio::io::duplex(64);
        let output: Box<dyn tokio::io::AsyncWrite + Unpin + Send> = if broken_output {
            let (writer, reader) = tokio::io::duplex(64);
            drop(reader);
            Box::new(writer)
        } else {
            Box::new(tokio::io::sink())
        };
        let task =
            mj_core::runtime::spawn(unix::run_acp_supervisor_with_streams(spec, input, output));
        crate::test_support::wait_for("descendant readiness", async {
            let (mut child, _) = ready.accept().await.unwrap();
            assert_eq!(child.read_u8().await.unwrap(), b'x');
        })
        .await;
        let mut held = Some(held);
        if !broken_output && !leader_exits {
            drop(held.take());
        }
        let result = tokio::time::timeout(crate::test_support::IO_TIMEOUT, task)
            .await
            .unwrap()
            .unwrap();
        if broken_output {
            assert!(format!("{:#}", result.unwrap_err()).contains("forward ACP supervisor output"));
        } else {
            result.unwrap();
        }
        let descendant: i32 =
            std::fs::read_to_string(root.path().join("descendant-writes.child-pid"))
                .unwrap()
                .parse()
                .unwrap();
        // Success acknowledges group exit, not merely that KILL was sent.
        // A planned reload's wait for this supervisor cannot finish earlier.
        assert_eq!(unsafe { libc::kill(descendant, 0) }, -1);
        assert_eq!(
            std::io::Error::last_os_error().raw_os_error(),
            Some(libc::ESRCH)
        );

        let size = std::fs::metadata(&marker).unwrap().len();
        tokio::time::sleep(Duration::from_millis(100)).await;
        assert_eq!(
            std::fs::metadata(&marker).unwrap().len(),
            size,
            "descendant must stop before working files are removed"
        );
    }
}

#[tokio::test]
async fn acp_supervisor_reports_bridge_that_closes_stdout_without_exiting() {
    let root = tempfile::tempdir().unwrap();
    let spec = AcpSupervisorSpec {
        command: "python3".into(),
        args: vec!["-c".into(), "import os, signal, time; signal.signal(signal.SIGTERM, signal.SIG_IGN); os.close(1); time.sleep(60)".into()],
        environment: BTreeMap::new(), excluded_environment: Vec::new(),
        cwd: root.path().to_owned(), harness_lease: None, node_lease: None,
    };
    let (input, _held_input) = tokio::io::duplex(64);
    let error = tokio::time::timeout(
        std::time::Duration::from_secs(10),
        unix::run_acp_supervisor_with_streams(spec, input, tokio::io::sink()),
    )
    .await
    .unwrap()
    .unwrap_err();
    assert!(format!("{error:#}").contains("did not exit after closing stdout"));
}

#[tokio::test]
async fn acp_supervisor_retires_cleanly_when_late_output_hits_closed_stdout() {
    let root = tempfile::tempdir().unwrap();
    let spec = AcpSupervisorSpec {
        command: "python3".into(),
        args: vec![
            "-c".into(),
            concat!(
                "import signal, sys\n",
                "signal.signal(signal.SIGTERM, signal.SIG_IGN)\n",
                "sys.stdout.write('r'); sys.stdout.flush()\n",
                "sys.stdin.read()\n",
                "sys.stdout.write('late-frame\\n'); sys.stdout.flush()\n",
            )
            .into(),
        ],
        environment: BTreeMap::new(),
        excluded_environment: Vec::new(),
        cwd: root.path().to_owned(),
        harness_lease: None,
        node_lease: None,
    };
    let (input, input_writer) = tokio::io::duplex(64);
    let (output, mut output_reader) = tokio::io::duplex(64);
    let task = mj_core::runtime::spawn(unix::run_acp_supervisor_with_streams(spec, input, output));
    let ready = crate::test_support::wait_for("bridge ready byte", output_reader.read_u8())
        .await
        .unwrap();
    assert_eq!(ready, b'r');
    drop(output_reader);
    drop(input_writer);
    let result = tokio::time::timeout(crate::test_support::IO_TIMEOUT, task)
        .await
        .unwrap()
        .unwrap();
    result.expect("planned retirement must succeed when late output hits closed stdout");
}

/// macOS caps a Unix socket address at 104 bytes, and worker roots under
/// `<data_dir>/workers/<session id>/` routinely pass that. The reviewer and
/// sub-agent sockets only bind under their own configuration, so proving that
/// `control.sock` binds and serves is enough to show the daemon no longer
/// trips over `sun_path`.
///
/// The daemon runs checkpoint-only so that the test owns its lifetime. A
/// daemon that starts a harness returns as soon as the bridge fails to
/// launch, and under load that return could drop the listener before the
/// status request was served, resetting the connection.
// Hard-won: d1744be0: normal worker roots exceeded sockaddr_un.sun_path and could not bind a socket.
#[tokio::test]
async fn a_worker_binds_its_sockets_under_a_root_longer_than_sun_path() {
    let temp = tempfile::tempdir().unwrap();
    let mut root = temp.path().to_owned();
    while root.join("control.sock").as_os_str().len() <= 120 {
        root.push("nested-worker-root-component");
    }
    std::fs::create_dir_all(&root).unwrap();
    assert!(
        root.join("control.sock").as_os_str().len()
            > mj_core::local_sockets::unix_socket_path_limit(),
        "the test root must be long enough to need the relative-name bind"
    );

    // Checkpoint-only startup refuses a root with no durable relay state, so
    // record one observation to write it.
    let mut durable = DurableRelay::open(&root, SESSION_ID, "1.0.0").unwrap();
    durable
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "saved-native-session".into(),
            resumed: true,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    drop(durable);

    let mut config = launch_config("profile-home-that-must-not-be-used");
    config.run_mode = mj_core::worker_launch::WorkerRunMode::CheckpointOnly;
    config.cwd = temp.path().to_owned();
    let daemon = mj_core::runtime::spawn(unix::run_daemon(root.clone(), config));

    let socket = root.join("control.sock");
    let stream = tokio::time::timeout(std::time::Duration::from_secs(10), async {
        loop {
            if let Ok(stream) = mj_core::local_sockets::connect_unix_stream(&socket) {
                break stream;
            }
            assert!(
                !daemon.is_finished(),
                "the daemon stopped before binding a long control socket path"
            );
            tokio::time::sleep(std::time::Duration::from_millis(10)).await;
        }
    })
    .await
    .unwrap();
    stream.set_nonblocking(true).unwrap();
    let stream = tokio::net::UnixStream::from_std(stream).unwrap();

    let (reader, mut writer) = stream.into_split();
    let request = RelayRequestEnvelope {
        request_id: "status-over-a-long-socket-path".into(),
        protocol_version: RELAY_PROTOCOL_VERSION,
        request: RelayRequest::Status,
    };
    let mut encoded = serde_json::to_vec(&request).unwrap();
    encoded.push(b'\n');
    writer.write_all(&encoded).await.unwrap();
    let response = BufReader::new(reader)
        .lines()
        .next_line()
        .await
        .unwrap()
        .unwrap();
    let response: RelayResponseEnvelope = serde_json::from_str(&response).unwrap();
    assert!(
        matches!(
            response.body,
            RelayResponseBody::Ok {
                payload: RelayResponsePayload::Status(_)
            }
        ),
        "a worker on a long root did not serve status: {:?}",
        response.body
    );

    writer.shutdown().await.unwrap();
    daemon.abort();
    assert!(
        daemon.await.unwrap_err().is_cancelled(),
        "the daemon must still have been serving when the test aborted it"
    );
}

/// Builds a repository whose staging blocks for `seconds`, by giving every
/// path a clean filter that sleeps. This is how a working tree with hundreds
/// of thousands of untracked files behaves for a review capture, at a size a
/// test can hold.
///
/// The tracked file is left modified on purpose. A capture only runs the clean
/// filter over the dirty tracked paths it stages, so a fixture whose tracked
/// files are all clean blocks only when Git happens to re-hash a racily-clean
/// entry, and the wait it is supposed to prove disappears on a fast machine.
fn repository_whose_staging_blocks(seconds: u32) -> tempfile::TempDir {
    let temp = tempfile::tempdir().unwrap();
    let repository = temp.path();
    git(repository, &["init", "-q", "."]);
    git(
        repository,
        &["config", "user.email", "test@example.invalid"],
    );
    git(repository, &["config", "user.name", "Test"]);
    std::fs::write(repository.join("tracked.txt"), "tracked\n").unwrap();
    git(repository, &["add", "tracked.txt"]);
    git(repository, &["commit", "-qm", "seed"]);
    git(
        repository,
        &[
            "config",
            "filter.slow.clean",
            &format!("sleep {seconds} && cat"),
        ],
    );
    std::fs::write(repository.join(".gitattributes"), "* filter=slow\n").unwrap();
    std::fs::write(repository.join("untracked.txt"), "untracked\n").unwrap();
    std::fs::write(
        repository.join("tracked.txt"),
        "tracked, and edited since\n",
    )
    .unwrap();
    temp
}

async fn worker_status(root: &Path) -> Result<mj_core::relay::RelayOperationalState, String> {
    let stream = tokio::net::UnixStream::connect(root.join("control.sock"))
        .await
        .map_err(|error| format!("connect: {error}"))?;
    let (read, mut write) = stream.into_split();
    let request = RelayRequestEnvelope {
        request_id: "startup-status".into(),
        protocol_version: RELAY_PROTOCOL_VERSION,
        request: RelayRequest::Status,
    };
    let mut bytes = serde_json::to_vec(&request).map_err(|error| format!("encode: {error}"))?;
    bytes.push(b'\n');
    write
        .write_all(&bytes)
        .await
        .map_err(|error| format!("write: {error}"))?;
    let mut reader = BufReader::new(read);
    let mut line = String::new();
    tokio::time::timeout(
        std::time::Duration::from_millis(250),
        reader.read_line(&mut line),
    )
    .await
    .map_err(|_| "timed out waiting for Status".to_owned())?
    .map_err(|error| format!("read: {error}"))?;
    let response: RelayResponseEnvelope =
        serde_json::from_str(&line).map_err(|error| format!("decode: {error}; line={line:?}"))?;
    match response.body {
        RelayResponseBody::Ok {
            payload: RelayResponsePayload::Status(state),
        } => Ok(state),
        body => Err(format!("Status returned {body:?}")),
    }
}

/// Whether the worker's startup record already names `step`.
///
/// The record outlives the worker, which makes it the reliable witness for a
/// step whose visible effect can vanish first: a worker whose harness exits at
/// once removes `control.sock` again during teardown.
fn startup_step_recorded(root: &Path, step: &str) -> bool {
    let Some(record) = std::fs::read(root.join(mj_core::relay::WORKER_STARTUP_FILE))
        .ok()
        .and_then(|bytes| serde_json::from_slice::<serde_json::Value>(&bytes).ok())
    else {
        return false;
    };
    record["steps"].as_array().is_some_and(|steps| {
        steps
            .iter()
            .any(|recorded| recorded["step"].as_str() == Some(step))
    })
}

/// A session that no review can run for must do no working-tree capture at
/// startup. This is the #1065 failure: the capture is proportional to the
/// working tree, so a session in a large tree never reached its control
/// socket, and a sub-agent child paid that cost for a review it is never given.
// Hard-won: 105769b9: a child in a 524GB workspace never bound its socket because startup always captured Git state.
#[tokio::test]
async fn a_session_without_review_capture_binds_its_socket_in_a_tree_that_cannot_be_staged() {
    // A capture would take a minute, so the startup record can prove the
    // worker published its relay before doing any working-tree capture.
    let workspace = repository_whose_staging_blocks(60);
    let temp = tempfile::tempdir().unwrap();
    let root = temp.path().join("worker");
    std::fs::create_dir_all(&root).unwrap();

    let mut config = launch_config("profile-home");
    config.cwd = workspace.path().to_owned();
    let daemon = mj_core::runtime::spawn(unix::run_daemon(root.clone(), config));

    let appeared = tokio::time::timeout(std::time::Duration::from_secs(30), async {
        loop {
            // `control.sock` alone is a momentary witness: the fake harness
            // exits at once, so the worker can bind, serve, and remove the
            // socket between two polls. `serving` is recorded only after the
            // bind succeeded, and that record survives the worker.
            if root.join("control.sock").exists() || startup_step_recorded(&root, "serving") {
                break true;
            }
            if daemon.is_finished() {
                break false;
            }
            tokio::time::sleep(std::time::Duration::from_millis(20)).await;
        }
    })
    .await
    .unwrap_or(false);
    // The startup record names the step a slow start stalled in.
    let steps =
        std::fs::read_to_string(root.join(mj_core::relay::WORKER_STARTUP_FILE)).unwrap_or_default();
    assert!(
        appeared,
        "an unreviewed session must not wait for a working-tree capture; startup steps: {steps}"
    );
    daemon.abort();
    let _ = daemon.await;
}

/// #1192: the worker answers the daemon during harness preparation, and the
/// status response names the step currently owned by the preparation task.
#[tokio::test]
async fn the_control_socket_answers_while_the_harness_is_prepared() {
    use std::os::unix::fs::PermissionsExt;
    let temp = tempfile::tempdir().unwrap();
    let root = temp.path().join("worker");
    std::fs::create_dir_all(&root).unwrap();
    // Selecting a built-in Codex bridge probes its version before ACP starts.
    let slow_harness = temp.path().join("codex-acp");
    std::fs::write(&slow_harness, format!(
        "#!/bin/sh\nif [ \"$1\" = --version ]; then /bin/sleep 3; echo '@brokkai/codex-acp {}'; exit 0; fi\nexit 1\n",
        mj_core::harness_runtime::CODEX_ACP_VERSION
    )).unwrap();
    std::fs::set_permissions(&slow_harness, std::fs::Permissions::from_mode(0o755)).unwrap();

    let mut config = launch_config("profile-home");
    config.bridge_command = "codex-acp".into();
    config.environment.insert(
        "PATH".into(),
        format!("{}:/usr/bin:/bin", temp.path().display()),
    );
    config.cwd = temp.path().to_owned();
    let daemon = mj_core::runtime::spawn(unix::run_daemon(root.clone(), config));

    let steps = || -> Vec<String> {
        std::fs::read(root.join(mj_core::relay::WORKER_STARTUP_FILE))
            .ok()
            .and_then(|bytes| serde_json::from_slice::<serde_json::Value>(&bytes).ok())
            .and_then(|record| record["steps"].as_array().cloned())
            .unwrap_or_default()
            .iter()
            .filter_map(|step| step["step"].as_str().map(str::to_owned))
            .collect()
    };
    let prepared_status = tokio::time::timeout(std::time::Duration::from_secs(30), async {
        loop {
            let recorded = steps();
            let preparing = recorded.iter().any(|step| step == "harness-resolve")
                && !recorded.iter().any(|step| step == "bridge-start");
            if preparing && let Ok(status) = worker_status(&root).await {
                break Some((recorded, status));
            }
            if daemon.is_finished() {
                break None;
            }
            tokio::time::sleep(std::time::Duration::from_millis(10)).await;
        }
    })
    .await
    .expect("the worker neither served nor stopped")
    .expect("worker stopped before serving during harness preparation");
    let (recorded, status) = prepared_status;
    assert!(matches!(
        status.harness_preparation,
        Some(mj_core::relay::HarnessPreparation::Preparing { ref step, .. })
            if step == "harness-resolve"
    ));
    let position = |name: &str| recorded.iter().position(|step| step == name);
    assert!(
        position("serving").is_some_and(|serving| {
            position("harness-resolve").is_some_and(|resolving| serving < resolving)
        }),
        "worker did not publish before harness preparation: {recorded:?}"
    );
    daemon.abort();
    assert!(daemon.await.unwrap_err().is_cancelled());
}

/// #1617: a harness that cannot be prepared ends the worker with the typed
/// startup failure its exit record carries, so the daemon stops restarting it
/// and shows why. It no longer leaves a relay that answers with no harness.
// Hard-won: #1617: a failed preparation left a live worker that could never run a turn.
#[tokio::test]
async fn a_harness_that_cannot_be_prepared_ends_the_worker_with_a_typed_failure() {
    let temp = tempfile::tempdir().unwrap();
    let root = temp.path().join("worker");
    std::fs::create_dir_all(&root).unwrap();
    let mut config = launch_config("profile-home");
    // Resolving a bridge that does not exist fails harness preparation.
    config.bridge_command = temp.path().join("missing-bridge");
    config.cwd = temp.path().to_owned();
    let daemon = mj_core::runtime::spawn(unix::run_daemon(root.clone(), config));
    let error = tokio::time::timeout(std::time::Duration::from_secs(60), daemon)
        .await
        .expect("a failed preparation must end the worker")
        .unwrap()
        .unwrap_err();
    let failure = error
        .downcast_ref::<mj_core::relay::WorkerHarnessStartupFailure>()
        .unwrap_or_else(|| panic!("untyped preparation failure: {error:#}"));
    assert!(
        failure
            .message
            .starts_with("harness preparation failed at harness-resolve: "),
        "{failure:?}"
    );
    assert!(
        !root.join("control.sock").exists(),
        "the failed worker left its control socket behind"
    );
}

/// Start a coordinator whose session has a ready checkpoint barrier, fed by a
/// runtime event channel of `capacity`. Returns the cut the barrier holds.
async fn coordinator_behind_a_ready_barrier(
    temp: &tempfile::TempDir,
    capacity: usize,
) -> (
    Arc<RelayCell>,
    mpsc::Sender<RuntimeEvent>,
    mpsc::Sender<()>,
    mj_core::runtime::JoinHandle<anyhow::Result<()>>,
    mj_core::relay::RelayCursor,
) {
    let mut durable = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    submit(
        &mut durable,
        "checkpoint-barrier",
        RelayCommand::BeginCheckpoint {
            reason: None,
            preserves_uncertain_steering: false,
        },
    );
    let relay = Arc::new(RelayCell::new(durable));
    let (event_tx, event_rx) = mpsc::channel(capacity);
    let (wake_tx, wake_rx) = mpsc::channel(1);
    let (command_tx, _command_rx) = mpsc::channel(4);
    let coordinator = mj_core::runtime::spawn(run_relay_coordinator(
        relay.clone(),
        event_rx,
        wake_rx,
        command_tx,
    ));
    event_tx
        .send(RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        })
        .await
        .unwrap();
    wait_until_async(
        || async {
            relay
                .read(move |relay| relay.operational_state().checkpoint_ready.is_some())
                .await
        },
        "the checkpoint barrier never became ready",
    )
    .await;
    let cut = relay
        .read(move |relay| relay.operational_state().checkpoint_ready.unwrap())
        .await;
    (relay, event_tx, wake_tx, coordinator, cut)
}

fn journaled_notices(relay: &Arc<RelayCell>) -> Vec<String> {
    relay.read_blocking(move |relay| {
        relay
            .events_after(0, RELAY_EVENT_GENESIS_DIGEST)
            .unwrap()
            .into_iter()
            .filter_map(|event| match event.observation {
                RelayObservation::Notice { message } => Some(message),
                _ => None,
            })
            .collect()
    })
}

/// Holding the worker's writes behind a ready barrier must not stop the
/// coordinator reading runtime events: a full bounded channel parks the ACP
/// runtime, and a parked runtime cannot act on anything, including the reply
/// to a question sent through the command channel. The coordinator keeps
/// draining; the relay keeps what can wait in memory and journals it, in
/// order, when the barrier ends.
// Hard-won: 634af0a3: a ready checkpoint barrier could stall ACP event draining on its bounded channel.
#[tokio::test]
async fn a_ready_barrier_keeps_draining_runtime_events_past_the_channel_capacity() {
    let temp = tempfile::tempdir().unwrap();
    let (relay, event_tx, wake_tx, coordinator, cut) =
        coordinator_behind_a_ready_barrier(&temp, 4).await;

    let sent: Vec<String> = (0..64)
        .map(|index| format!("held notice {index}"))
        .collect();
    for message in &sent {
        tokio::time::timeout(
            std::time::Duration::from_secs(5),
            event_tx.send(RuntimeEvent::Notice {
                message: message.clone(),
            }),
        )
        .await
        .expect("the coordinator stopped draining runtime events behind the barrier")
        .unwrap();
    }
    wait_until(
        || event_tx.capacity() == 4,
        "the coordinator never drained the channel",
    )
    .await;
    assert_eq!(
        relay
            .read(move |relay| relay.operational_state().latest_ordinal)
            .await,
        cut.ordinal
    );
    assert!(journaled_notices(&relay).is_empty());

    relay
        .write(move |relay| {
            submit(
                relay,
                "checkpoint-release",
                RelayCommand::ReleaseCheckpoint {
                    barrier_command_id: "checkpoint-barrier".into(),
                },
            )
        })
        .await;
    assert_eq!(journaled_notices(&relay), sent);

    drop(event_tx);
    drop(wake_tx);
    coordinator.await.unwrap().unwrap();
}

/// A question the harness asks while a barrier holds its cut is journaled at
/// once, so a person can see and answer it; the cut is spoiled, as any sign of
/// the agent at work spoils it. The answer travels to the runtime through the
/// command channel, which the hold never touches.
#[tokio::test]
async fn a_question_during_a_ready_barrier_is_journaled_at_once() {
    let temp = tempfile::tempdir().unwrap();
    let (relay, event_tx, wake_tx, coordinator, cut) =
        coordinator_behind_a_ready_barrier(&temp, 16).await;
    event_tx
        .send(RuntimeEvent::Notice {
            message: "before the question".into(),
        })
        .await
        .unwrap();
    event_tx
        .send(RuntimeEvent::ElicitationRequested {
            request: mj_core::elicitation::ElicitationRequest {
                id: "question-1".into(),
                message: "May I continue?".into(),
                title: None,
                description: None,
                fields: Vec::new(),
                tool_permission: None,
            },
        })
        .await
        .unwrap();
    let asked = || async {
        relay
            .read(move |relay| {
                relay
                    .events_after(0, RELAY_EVENT_GENESIS_DIGEST)
                    .unwrap()
                    .into_iter()
                    .find_map(|event| match event.observation {
                        RelayObservation::ElicitationRequested { request }
                            if request.id == "question-1" =>
                        {
                            Some(event.ordinal)
                        }
                        _ => None,
                    })
            })
            .await
    };
    wait_until_async(
        || async { asked().await.is_some() },
        "the question never reached the journal",
    )
    .await;
    assert!(asked().await.unwrap() > cut.ordinal);
    assert_eq!(journaled_notices(&relay), vec!["before the question"]);
    assert!(!relay.read(move |relay| relay.worker_writes_held()).await);

    drop(event_tx);
    drop(wake_tx);
    coordinator.await.unwrap().unwrap();
}

#[tokio::test]
async fn expired_mailbox_hook_lease_starts_idle_wake_without_another_request() {
    let temp = tempfile::tempdir().unwrap();
    let relay = Arc::new(RelayCell::new(
        DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap(),
    ));
    let (event_tx, event_rx) = runtime_event_channel();
    let (wake_tx, wake_rx) = mpsc::channel(1);
    let (command_tx, mut command_rx) = mpsc::channel(4);
    let coordinator = mj_core::runtime::spawn(run_relay_coordinator(
        relay.clone(),
        event_rx,
        wake_rx,
        command_tx,
    ));
    event_tx
        .send(RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    wait_until_async(
        || async {
            relay
                .read(|relay| {
                    relay
                        .events_after(0, RELAY_EVENT_GENESIS_DIGEST)
                        .unwrap()
                        .iter()
                        .any(|record| {
                            matches!(
                                record.observation,
                                RelayObservation::SessionConfigured { .. }
                            )
                        })
                })
                .await
        },
        "the relay coordinator did not configure its session",
    )
    .await;

    relay
        .write(|durable| submit(durable, "lease-timer-active-prompt", prompt("active")))
        .await;
    unix::wake_dispatch(&relay, &wake_tx).unwrap();
    let active = next_command(&mut command_rx).await;
    assert_prompt(active, "lease-timer-active-prompt", "active");

    let event = mj_core::mailbox::MailboxEvent {
        key: "parent:message:lease-timer".into(),
        source: "parent".into(),
        wake: true,
        created_at_ms: mj_core::clock::epoch_millis().max(0) as u64,
        body: mj_core::mailbox::MailboxEventBody::ParentMessage {
            text: "Wake after the hook lease expires.".into(),
        },
    };
    relay
        .write(move |durable| {
            submit(
                durable,
                "mailbox-lease-timer-event",
                RelayCommand::DeliverMailboxEvent {
                    event: event.clone(),
                },
            );
            durable
                .record_observation(RelayObservation::MailboxHookLeaseCreated {
                    lease: mj_core::relay::MailboxHookLease {
                        lease_id: "mailbox-hook-timer-test".into(),
                        events: vec![event],
                        hook_event: "PostToolUse".into(),
                        expires_at_ms: mj_core::clock::epoch_millis().saturating_add(2_000),
                        steering: None,
                    },
                })
                .unwrap();
        })
        .await;
    unix::wake_dispatch(&relay, &wake_tx).unwrap();
    event_tx
        .send(RuntimeEvent::PromptFinished {
            diagnostic: None,
            request_id: "lease-timer-active-prompt".into(),
            stop_reason: "end_turn".into(),
            usage: None,
        })
        .unwrap();
    wait_until_async(
        || async {
            relay
                .read(|relay| {
                    relay
                        .events_after(0, RELAY_EVENT_GENESIS_DIGEST)
                        .unwrap()
                        .iter()
                        .any(|record| {
                            matches!(
                                &record.observation,
                                RelayObservation::CommandCompleted { command_id, .. }
                                    if command_id == "lease-timer-active-prompt"
                            )
                        })
                })
                .await
        },
        "the active turn did not finish before the mailbox lease expired",
    )
    .await;
    assert!(
        relay
            .read(|relay| relay
                .mailbox_hook_lease_deadline()
                .is_some_and(|deadline| deadline > mj_core::clock::epoch_millis()))
            .await,
        "the turn must finish while the hook lease is still live"
    );

    let wake = tokio::time::timeout(std::time::Duration::from_secs(5), command_rx.recv())
        .await
        .expect("the expired lease timer did not start the wake prompt")
        .expect("the relay coordinator closed the command channel");
    let CommandRequest::Prompt { request_id, .. } = wake else {
        panic!("expected the mailbox wake to dispatch as a prompt");
    };
    assert!(request_id.starts_with("mailbox-wake-"));

    drop(event_tx);
    drop(wake_tx);
    coordinator.await.unwrap().unwrap();
}

#[tokio::test]
async fn cpu_usage_answers_from_the_sampler_without_journaling() {
    let temp = tempfile::tempdir().unwrap();
    let relay = Arc::new(RelayCell::new(
        DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap(),
    ));
    let (wake, _wakes) = mpsc::channel(1);
    let (fatal, _errors) = mpsc::channel(1);
    let (cpu, receiver) = tokio::sync::watch::channel(Ok(None));
    let (server, client) = tokio::net::UnixStream::pair().unwrap();
    let task = mj_core::runtime::spawn(unix::serve_client_with_memory(
        server,
        relay.clone(),
        wake,
        Err("no credentials".into()),
        unix::ConnectionRuntime {
            cpu: Some(receiver),
            ..Default::default()
        },
        fatal,
    ));
    let mut client = BufReader::new(client);
    let usage = mj_core::cpu_usage::SessionCpuUsage {
        scope: Default::default(),
        recent_permille: 230,
        hourly_permille: 100,
        hourly_covered_secs: 20,
        online_cpus: 4,
    };
    for value in [
        Ok(None),
        Ok(Some(usage)),
        Err("measurement denied".to_owned()),
    ] {
        let _ = cpu.send_replace(value.clone());
        let request = RelayRequestEnvelope {
            request_id: "cpu".into(),
            protocol_version: RELAY_PROTOCOL_VERSION,
            request: RelayRequest::CpuUsage,
        };
        let mut bytes = serde_json::to_vec(&request).unwrap();
        bytes.push(b'\n');
        client.get_mut().write_all(&bytes).await.unwrap();
        let mut line = String::new();
        tokio::time::timeout(
            std::time::Duration::from_secs(2),
            client.read_line(&mut line),
        )
        .await
        .unwrap()
        .unwrap();
        let response: RelayResponseEnvelope = serde_json::from_str(&line).unwrap();
        match (value, response.body) {
            (
                Ok(expected),
                RelayResponseBody::Ok {
                    payload: RelayResponsePayload::CpuUsage { usage },
                },
            ) => assert_eq!(usage, expected),
            (Err(expected), RelayResponseBody::Error { error }) => {
                assert_eq!(error.message, expected);
                assert!(!error.retryable);
            }
            other => panic!("{other:?}"),
        }
        assert_eq!(relay.read(move |relay| relay.latest_ordinal()).await, 0);
    }
    drop(client);
    task.await.unwrap().unwrap();
}

/// A sub-agent's coordinator: it observes its agent's work when a prompt ends.
async fn run_capturing_coordinator(
    relay: Arc<RelayCell>,
    events: mpsc::Receiver<RuntimeEvent>,
    wakes: mpsc::Receiver<()>,
    commands: mpsc::Sender<CommandRequest>,
    observer: crate::work_facts::WorkObserver,
) -> anyhow::Result<()> {
    let (shell_events, _shell_events_rx) = mpsc::channel(1);
    let shells = crate::user_shell::UserShellRegistry::new(
        std::env::current_dir()?,
        BTreeMap::new(),
        shell_events,
    );
    unix::run_relay_coordinator_with_verdict(
        relay,
        events,
        wakes,
        commands,
        shells,
        None,
        None,
        Some(observer),
    )
    .await
}

/// The facts a prompt's published outcome carries, once it is published:
/// `Some(None)` is an outcome without any.
fn prompt_outcome_facts(relay: &Arc<RelayCell>) -> Option<Option<mj_core::work_facts::WorkFacts>> {
    relay.read_blocking(move |relay| {
        relay
            .events_after(0, RELAY_EVENT_GENESIS_DIGEST)
            .unwrap()
            .into_iter()
            .find_map(|event| match event.observation {
                RelayObservation::CommandCompleted {
                    outcome: mj_core::relay::RelayCommandOutcome::Prompt { work_facts, .. },
                    ..
                } => Some(work_facts.map(|facts| *facts)),
                _ => None,
            })
    })
}

/// A fake `git` whose `status` announces itself and then waits for a release
/// file, so a test can hold the capture open.
#[cfg(unix)]
fn gated_git(directory: &Path, release: bool) -> PathBuf {
    use std::os::unix::fs::PermissionsExt;
    let git = directory.join("gated-git");
    let wait = if release {
        r#"while [ ! -f "$dir/release" ]; do sleep 0.01; done"#
    } else {
        r#"while true; do sleep 0.05; done"#
    };
    std::fs::write(
        &git,
        format!(
            r#"#!/bin/sh
dir="$2"; command="$3"
sha=1111111111111111111111111111111111111111
case "$command" in
  status) touch "$dir/status.started"; {wait}
          printf '# branch.oid %s\000# branch.head main\000? notes.txt\000' "$sha" ;;
  log) printf '%s\000The subject\n' "$sha" ;;
  *) exit 2 ;;
esac
"#
        ),
    )
    .unwrap();
    std::fs::set_permissions(&git, std::fs::Permissions::from_mode(0o755)).unwrap();
    git
}

#[cfg(unix)]
fn capture_observer(
    relay: &Arc<RelayCell>,
    directory: &Path,
    git: PathBuf,
) -> crate::work_facts::WorkObserver {
    crate::work_facts::WorkObserver {
        session_id: SESSION_ID.into(),
        worker_pid: std::process::id(),
        directory: directory.to_path_buf(),
        git: git.into(),
        harness_ready_ms: relay.read_blocking(move |relay| relay.harness_ready_clock()),
        children: Default::default(),
    }
}

/// A sub-agent's prompt outcome is published with the facts its worker observed,
/// and the next prompt, which this task dispatches only after the outcome is
/// recorded, waits for the observation.
#[cfg(unix)]
#[tokio::test]
async fn a_sub_agents_prompt_outcome_carries_its_facts_and_the_next_prompt_waits_for_them() {
    let temp = tempfile::tempdir().unwrap();
    let work = tempfile::tempdir().unwrap();
    let mut durable = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    submit(&mut durable, "prompt-first", prompt("first"));
    submit(&mut durable, "prompt-second", prompt("second"));
    let relay = Arc::new(RelayCell::new(durable));
    let git = gated_git(work.path(), true);
    let observer = capture_observer(&relay, work.path(), git);
    let (event_tx, event_rx) = runtime_event_channel();
    let (_wake_tx, wake_rx) = mpsc::channel(1);
    let (command_tx, mut command_rx) = mpsc::channel(4);
    let coordinator = mj_core::runtime::spawn(run_capturing_coordinator(
        relay.clone(),
        event_rx,
        wake_rx,
        command_tx,
        observer,
    ));
    event_tx
        .send(RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    assert_prompt(command_rx.recv().await.unwrap(), "prompt-first", "first");
    event_tx
        .send(agent_output("visible before capture", "capture-text"))
        .unwrap();
    event_tx
        .send(RuntimeEvent::PromptFinished {
            diagnostic: None,
            request_id: "prompt-first".into(),
            stop_reason: "end_turn".into(),
            usage: None,
        })
        .unwrap();
    // The capture is running (its Git read has started and is held): nothing is
    // published and the second prompt has not been dispatched.
    wait_for("the capture to start", async {
        while !work.path().join("status.started").exists() {
            tokio::task::yield_now().await;
        }
    })
    .await;
    assert!(command_rx.try_recv().is_err(), "the next turn started");
    assert_eq!(prompt_outcome_facts(&relay), None, "published early");
    assert!(relay.read(|state| state.events_after(0, RELAY_EVENT_GENESIS_DIGEST).unwrap()
        .iter().any(|event| matches!(&event.observation,
            RelayObservation::SessionUpdate { update } if matches!(update.as_ref(), SessionUpdate::AgentMessageChunk(_))
        ))).await, "pending text must be visible while facts capture is blocked");

    std::fs::write(work.path().join("release"), "").unwrap();
    assert_prompt(command_rx.recv().await.unwrap(), "prompt-second", "second");
    let facts = prompt_outcome_facts(&relay)
        .expect("the outcome is published")
        .expect("with the facts");
    let tree = facts.worktree.known().expect("the working tree was read");
    assert!(tree.shown.iter().any(|path| path.path == "notes.txt"));
    assert!(facts.processes.known().is_some(), "{:?}", facts.processes);
    drop(event_tx);
    drop(_wake_tx);
    let _ = coordinator.await;
}

/// The harness stopping while the observation runs ends it: the outcome is
/// published with the facts unavailable and the reason, and the event that
/// stopped it is recorded after the outcome.
#[cfg(unix)]
// Hard-won: a09de965f follow-up: startup expiry's event drain overflowed the capture coordinator's stack.
#[tokio::test]
async fn a_capture_cancelled_by_the_harness_stopping_publishes_unavailable_facts() {
    let temp = tempfile::tempdir().unwrap();
    let work = tempfile::tempdir().unwrap();
    let mut durable = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    submit(&mut durable, "prompt-only", prompt("only"));
    let relay = Arc::new(RelayCell::new(durable));
    // A Git read that never ends: only the stop can end the capture.
    let git = gated_git(work.path(), false);
    let observer = capture_observer(&relay, work.path(), git);
    let (event_tx, event_rx) = runtime_event_channel();
    let (_wake_tx, wake_rx) = mpsc::channel(1);
    let (command_tx, mut command_rx) = mpsc::channel(4);
    let coordinator = mj_core::runtime::spawn(run_capturing_coordinator(
        relay.clone(),
        event_rx,
        wake_rx,
        command_tx,
        observer,
    ));
    event_tx
        .send(RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    assert_prompt(command_rx.recv().await.unwrap(), "prompt-only", "only");
    event_tx
        .send(RuntimeEvent::PromptFinished {
            diagnostic: None,
            request_id: "prompt-only".into(),
            stop_reason: "end_turn".into(),
            usage: None,
        })
        .unwrap();
    wait_for("the capture to start", async {
        while !work.path().join("status.started").exists() {
            tokio::task::yield_now().await;
        }
    })
    .await;
    event_tx.send(RuntimeEvent::Stopped).unwrap();
    coordinator.await.unwrap().unwrap();
    let facts = prompt_outcome_facts(&relay)
        .expect("the outcome is published")
        .expect("with facts that say they are unavailable");
    assert!(
        matches!(
            &facts.worktree,
            mj_core::work_facts::Observed::Unavailable { reason }
                if reason.contains("harness stopped")
        ),
        "{facts:?}"
    );
    assert!(facts.processes.known().is_none());
}

/// A Git read that never returns must not hold the turn's outcome, or the
/// commands behind it: a cancellation accepted during the observation ends it,
/// the outcome is published with the facts unavailable, and the Git read is
/// killed with the dropped observation.
#[cfg(unix)]
#[tokio::test]
async fn a_cancellation_accepted_during_a_capture_ends_it() {
    let temp = tempfile::tempdir().unwrap();
    let work = tempfile::tempdir().unwrap();
    let mut durable = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    submit(&mut durable, "prompt-only", prompt("only"));
    let relay = Arc::new(RelayCell::new(durable));
    let git = gated_git(work.path(), false);
    let observer = capture_observer(&relay, work.path(), git);
    let (event_tx, event_rx) = runtime_event_channel();
    let (wake_tx, wake_rx) = mpsc::channel(1);
    let (command_tx, mut command_rx) = mpsc::channel(4);
    let coordinator = mj_core::runtime::spawn(run_capturing_coordinator(
        relay.clone(),
        event_rx,
        wake_rx,
        command_tx,
        observer,
    ));
    event_tx
        .send(RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    assert_prompt(command_rx.recv().await.unwrap(), "prompt-only", "only");
    event_tx
        .send(RuntimeEvent::PromptFinished {
            diagnostic: None,
            request_id: "prompt-only".into(),
            stop_reason: "end_turn".into(),
            usage: None,
        })
        .unwrap();
    wait_for("the capture to start", async {
        while !work.path().join("status.started").exists() {
            tokio::task::yield_now().await;
        }
    })
    .await;
    assert_eq!(prompt_outcome_facts(&relay), None, "published early");

    relay
        .write(move |relay| submit(relay, "cancel-1", RelayCommand::Cancel))
        .await;
    wake_tx.send(()).await.unwrap();
    wait_for("the outcome to be published", async {
        while prompt_outcome_facts(&relay).is_none() {
            tokio::task::yield_now().await;
        }
    })
    .await;
    let facts = prompt_outcome_facts(&relay).unwrap().expect("with facts");
    assert!(
        matches!(
            &facts.worktree,
            mj_core::work_facts::Observed::Unavailable { reason }
                if reason.contains("cancellation or close")
        ),
        "{facts:?}"
    );
    drop(event_tx);
    drop(wake_tx);
    let _ = coordinator.await;
}

/// A cancellation accepted before the finishing event is drained is waiting for
/// the same task that would observe the turn, and its wake may already be spent:
/// the capture must see it on entry, not only when another wake comes.
#[cfg(unix)]
#[tokio::test]
async fn a_cancellation_accepted_before_a_capture_starts_ends_it() {
    let temp = tempfile::tempdir().unwrap();
    let work = tempfile::tempdir().unwrap();
    let mut durable = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    submit(&mut durable, "prompt-only", prompt("only"));
    let relay = Arc::new(RelayCell::new(durable));
    let git = gated_git(work.path(), false);
    let observer = capture_observer(&relay, work.path(), git);
    let (event_tx, event_rx) = runtime_event_channel();
    let (wake_tx, wake_rx) = mpsc::channel(1);
    let (command_tx, mut command_rx) = mpsc::channel(4);
    let coordinator = mj_core::runtime::spawn(run_capturing_coordinator(
        relay.clone(),
        event_rx,
        wake_rx,
        command_tx,
        observer,
    ));
    event_tx
        .send(RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    assert_prompt(command_rx.recv().await.unwrap(), "prompt-only", "only");
    // Accepted with no wake sent, then the turn finishes: the cancellation is
    // still undelivered when the capture starts.
    relay
        .write(move |relay| submit(relay, "cancel-1", RelayCommand::Cancel))
        .await;
    event_tx
        .send(RuntimeEvent::PromptFinished {
            diagnostic: None,
            request_id: "prompt-only".into(),
            stop_reason: "end_turn".into(),
            usage: None,
        })
        .unwrap();
    wait_for("the outcome to be published", async {
        while prompt_outcome_facts(&relay).is_none() {
            tokio::task::yield_now().await;
        }
    })
    .await;
    let facts = prompt_outcome_facts(&relay).unwrap().expect("with facts");
    assert!(
        matches!(
            &facts.worktree,
            mj_core::work_facts::Observed::Unavailable { reason }
                if reason.contains("cancellation or close")
        ),
        "{facts:?}"
    );
    drop(event_tx);
    drop(wake_tx);
    let _ = coordinator.await;
}

/// A session that is not a sub-agent has no observer, and its outcome says
/// nothing of facts.
#[tokio::test]
async fn an_ordinary_sessions_prompt_outcome_carries_no_facts() {
    let temp = tempfile::tempdir().unwrap();
    let mut durable = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    submit(&mut durable, "prompt-only", prompt("only"));
    let relay = Arc::new(RelayCell::new(durable));
    let (event_tx, event_rx) = runtime_event_channel();
    let (_wake_tx, wake_rx) = mpsc::channel(1);
    let (command_tx, mut command_rx) = mpsc::channel(4);
    let coordinator = mj_core::runtime::spawn(run_relay_coordinator(
        relay.clone(),
        event_rx,
        wake_rx,
        command_tx,
    ));
    event_tx
        .send(RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    assert_prompt(command_rx.recv().await.unwrap(), "prompt-only", "only");
    event_tx
        .send(RuntimeEvent::PromptFinished {
            diagnostic: None,
            request_id: "prompt-only".into(),
            stop_reason: "end_turn".into(),
            usage: None,
        })
        .unwrap();
    wait_for_relay_state(&relay, |state| state.active_prompt.is_none()).await;
    assert_eq!(prompt_outcome_facts(&relay), Some(None));
    drop(event_tx);
    drop(_wake_tx);
    let _ = coordinator.await;
}

#[test]
fn push_gate_startup_and_environment_follow_harness_and_primary_ownership() {
    for harness in [HarnessKind::Codex, HarnessKind::Claude, HarnessKind::Muse] {
        let temp = tempfile::tempdir().unwrap();
        let repository = git_repository(&temp);
        let mut launch = launch_config("/test/profile");
        launch.cwd = repository.clone();
        launch.harness = harness;
        launch.review_trigger = mj_core::config::ReviewTrigger::Push;
        launch
            .environment
            .insert("MJ_REVIEW_GATE".into(), "inherited".into());
        let notices = super::harness_launch::prepare_review_gate(&launch).unwrap();
        let spec = super::harness_launch::primary_supervisor_spec(&launch);
        if harness == HarnessKind::Muse {
            assert_eq!(
                notices,
                vec![
                    "Before-push review is not available for Muse Code; this session runs without review."
                ]
            );
            assert!(!repository.join(".git/hooks/pre-push").exists());
            assert!(!spec.environment.contains_key("MJ_REVIEW_GATE"));
            assert!(
                spec.excluded_environment
                    .iter()
                    .any(|name| name == "MJ_REVIEW_GATE")
            );
        } else {
            assert!(notices.is_empty());
            assert!(
                std::fs::read_to_string(repository.join(".git/hooks/pre-push"))
                    .unwrap()
                    .contains("# mj-review-gate")
            );
            assert_eq!(spec.environment["MJ_REVIEW_GATE"], "1");
        }
        // The controller writes Off for workers that borrow the workspace.
        launch.review_trigger = mj_core::config::ReviewTrigger::Off;
        launch.environment.insert(
            mj_core::worker_launch::SESSION_MANAGED_SUBAGENT_ENV.into(),
            "1".into(),
        );
        assert!(
            super::harness_launch::prepare_review_gate(&launch)
                .unwrap()
                .is_empty()
        );
        assert!(
            !super::harness_launch::primary_supervisor_spec(&launch)
                .environment
                .contains_key("MJ_REVIEW_GATE")
        );
        launch
            .environment
            .remove(mj_core::worker_launch::SESSION_MANAGED_SUBAGENT_ENV);
        launch.review_trigger = mj_core::config::ReviewTrigger::Off;
        assert!(
            !super::harness_launch::primary_supervisor_spec(&launch)
                .environment
                .contains_key("MJ_REVIEW_GATE")
        );
    }
}

#[test]
fn an_owning_orchestrator_pins_the_start_and_installs_the_push_gate() {
    let temp = tempfile::tempdir().unwrap();
    let repository = git_repository(&temp);
    let mut launch = launch_config("/test/profile");
    launch.cwd = repository.clone();
    launch.session_id = "review-child".into();
    launch.harness = HarnessKind::Codex;
    launch.review_trigger = mj_core::config::ReviewTrigger::Push;
    launch.environment.insert(
        mj_core::worker_launch::SESSION_MANAGED_SUBAGENT_ENV.into(),
        "1".into(),
    );
    let start = git(&repository, &["rev-parse", "HEAD"]);
    assert!(launch.prepares_review() && launch.review_gate());
    let notices = super::harness_launch::prepare_review_gate(&launch).unwrap();
    assert!(notices.is_empty());
    assert!(repository.join(".git/hooks/pre-push").exists());
    assert!(
        super::harness_launch::primary_supervisor_spec(&launch)
            .environment
            .contains_key("MJ_REVIEW_GATE")
    );
    std::fs::write(repository.join("tracked.rs"), "fn main() { work(); }\n").unwrap();
    git(&repository, &["commit", "-qam", "child work"]);
    assert_eq!(
        mj_worker_review::capture::review_start_head(
            &mj_checkpoint::archive::SystemGit,
            &repository,
            "review-child"
        )
        .unwrap(),
        Some(start),
        "the first review covers the commits made after the child started"
    );
    // A harness that cannot offer the tools records nothing and says nothing.
    launch.session_id = "muse-child".into();
    launch.harness = HarnessKind::Muse;
    launch.review_trigger = mj_core::config::ReviewTrigger::Off;
    assert!(!launch.prepares_review());
    assert!(
        super::harness_launch::prepare_review_gate(&launch)
            .unwrap()
            .is_empty()
    );
}

#[test]
fn push_gate_startup_reports_a_refused_hook_install_once() {
    let temp = tempfile::tempdir().unwrap();
    let repository = git_repository(&temp);
    let hooks = repository.join(".git/hooks");
    std::fs::write(hooks.join("pre-push"), "existing hook").unwrap();
    std::fs::write(hooks.join("pre-push.before-mj"), "existing backup").unwrap();
    let mut launch = launch_config("/test/profile");
    launch.cwd = repository.clone();
    launch.review_trigger = mj_core::config::ReviewTrigger::Push;
    let notices = super::harness_launch::prepare_review_gate(&launch).unwrap();
    assert_eq!(notices.len(), 1);
    assert!(notices[0].contains(&hooks.join("pre-push.before-mj").display().to_string()));
    assert!(notices[0].contains("the gate is not installed"));
    assert_eq!(
        std::fs::read_to_string(hooks.join("pre-push")).unwrap(),
        "existing hook"
    );
}

/// The harness preparation joins an attach's state before the relay digests
/// it. A preparation that moves on while the relay itself is unchanged must
/// still bring the whole state back, or the controller keeps a stale one.
#[tokio::test]
async fn a_changed_preparation_is_never_taken_for_a_known_state() {
    let temp = tempfile::tempdir().unwrap();
    let relay = Arc::new(RelayCell::new(
        DurableRelay::open(temp.path(), SESSION_ID, "test").unwrap(),
    ));
    let attach = |known: Option<String>| RelayRequestEnvelope {
        request_id: "attach".into(),
        protocol_version: RELAY_PROTOCOL_VERSION,
        request: RelayRequest::Attach {
            after_ordinal: 0,
            after_digest: RELAY_EVENT_GENESIS_DIGEST.into(),
            known_state_digest: known,
        },
    };
    let preparing = mj_core::relay::HarnessPreparation::Preparing {
        step: "harness-profile".into(),
        since_ms: 1,
    };
    let RelayResponseBody::Ok {
        payload:
            RelayResponsePayload::Attached {
                state,
                state_digest,
                ..
            },
    } = unix::handle_request(&relay, attach(None), Some(preparing.clone()))
        .await
        .unwrap()
        .body
    else {
        panic!("expected the whole state");
    };
    assert_eq!(state.harness_preparation, Some(preparing.clone()));
    let held = state_digest.unwrap();

    let unchanged = unix::handle_request(&relay, attach(Some(held.clone())), Some(preparing))
        .await
        .unwrap()
        .body;
    assert!(matches!(
        unchanged,
        RelayResponseBody::Ok {
            payload: RelayResponsePayload::AttachedWithKnownState { .. }
        }
    ));
    let RelayResponseBody::Ok {
        payload: RelayResponsePayload::Attached { state, .. },
    } = unix::handle_request(
        &relay,
        attach(Some(held)),
        Some(mj_core::relay::HarnessPreparation::Started),
    )
    .await
    .unwrap()
    .body
    else {
        panic!("a changed preparation must resend the state");
    };
    assert_eq!(
        state.harness_preparation,
        Some(mj_core::relay::HarnessPreparation::Started)
    );
}

/// A change wait answers when the relay changes and not before, and with the
/// values it was given once its bound passes without a change. Every relay
/// change takes the relay lock, so the lock's release is what wakes it.
#[tokio::test(start_paused = true)]
async fn a_change_wait_answers_on_a_relay_change_or_at_its_bound() {
    let temp = tempfile::tempdir().unwrap();
    let relay = Arc::new(RelayCell::new(
        DurableRelay::open(temp.path(), SESSION_ID, "test").unwrap(),
    ));
    let feed = super::subagents::SubagentFeed::default();
    let current = || async {
        let mut state = relay.read(move |relay| relay.operational_state()).await;
        state.harness_preparation = None;
        (
            state.latest_ordinal,
            mj_core::relay::relay_state_digest(&state).unwrap(),
        )
    };
    let observed = |body: RelayResponseBody| match body {
        RelayResponseBody::Ok {
            payload:
                RelayResponsePayload::ChangeObserved {
                    latest_ordinal,
                    state_digest,
                    subagent_queue_changed,
                    guardian_queue_changed: false,
                    ..
                },
        } => (latest_ordinal, state_digest, subagent_queue_changed),
        other => panic!("expected an observed change, got {other:?}"),
    };
    let (ordinal, digest) = current().await;

    let started = tokio::time::Instant::now();
    let quiet = unix::wait_for_change(
        &relay,
        None,
        None,
        &feed,
        &mut 0,
        &mut 0,
        false,
        ordinal,
        Some(&digest),
    )
    .await
    .unwrap();
    assert_eq!(observed(quiet), (ordinal, digest.clone(), false));
    assert_eq!(started.elapsed(), mj_core::relay::RELAY_CHANGE_WAIT_BOUND);

    let started = tokio::time::Instant::now();
    let mut guardian_generation = 0;
    let mut git_ref_generation = 0;
    let wait = unix::wait_for_change(
        &relay,
        None,
        None,
        &feed,
        &mut guardian_generation,
        &mut git_ref_generation,
        false,
        ordinal,
        Some(&digest),
    );
    let record = async {
        tokio::time::sleep(std::time::Duration::from_secs(1)).await;
        relay
            .write(move |relay| {
                relay
                    .record_observation(RelayObservation::Warning {
                        message: "something happened".into(),
                    })
                    .unwrap()
            })
            .await;
    };
    let (changed, ()) = tokio::join!(wait, record);
    let (latest, changed_digest, _) = observed(changed.unwrap());
    assert_eq!(latest, ordinal + 1);
    assert_ne!(changed_digest, digest);
    assert_eq!(started.elapsed(), std::time::Duration::from_secs(1));

    let stale = unix::wait_for_change(
        &relay,
        None,
        None,
        &feed,
        &mut 0,
        &mut 0,
        false,
        ordinal,
        Some(&digest),
    )
    .await
    .unwrap();
    assert_eq!(
        observed(stale).0,
        ordinal + 1,
        "a stale view is answered at once"
    );

    // Waits only observe the relay, so two of them on an unchanged relay stay
    // idle until their bound instead of waking each other.
    let (ordinal, digest) = current().await;
    let started = tokio::time::Instant::now();
    let mut second_guardian_generation = 0;
    let mut second_git_ref_generation = 0;
    let (first, second) = tokio::join!(
        unix::wait_for_change(
            &relay,
            None,
            None,
            &feed,
            &mut guardian_generation,
            &mut git_ref_generation,
            false,
            ordinal,
            Some(&digest)
        ),
        unix::wait_for_change(
            &relay,
            None,
            None,
            &feed,
            &mut second_guardian_generation,
            &mut second_git_ref_generation,
            false,
            ordinal,
            Some(&digest)
        ),
    );
    assert_eq!(observed(first.unwrap()).0, ordinal);
    assert_eq!(observed(second.unwrap()).0, ordinal);
    assert_eq!(started.elapsed(), mj_core::relay::RELAY_CHANGE_WAIT_BOUND);
}

#[test]
fn antigravity_connected_with_hook_publishes_steering_and_enables_automatic_steering() {
    let temp = tempfile::tempdir().unwrap();
    let relay = Arc::new(RelayCell::new(
        DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap(),
    ));
    relay.write_blocking(move |locked| {
        locked.set_turn_verdict_harness(mj_core::config::HarnessKind::Antigravity);
        locked.set_steering_delivery_mode(mj_core::config::HarnessKind::Antigravity, true);
    });
    let mut in_flight = BTreeMap::new();
    unix::record_runtime_event(
        &relay,
        &mut in_flight,
        RuntimeEvent::Connected {
            agent_name: Some("antigravity".into()),
            agent_version: Some("1.5.11".into()),
            protocol_version: Some(ProtocolVersion::V1),
            capabilities: Some(Box::new(AgentCapabilities::default())),
            agent_info: Some(Implementation::new("antigravity", "1.5.11")),
            steering_supported: Some(true),
        },
    )
    .unwrap();

    relay.write_blocking(move |locked| {
        assert_eq!(locked.operational_state().steering_supported, Some(true));
        // Verify automatic steering is enabled by starting a turn and queueing a follow-up prompt.
        locked.set_acp_ready(true);
        locked
            .record_observation(RelayObservation::SessionOpened {
                native_session_id: "agy-conv-connected".into(),
                resumed: false,
                native_continuity_lost: false,
                replaced_unused_native_session_id: None,
            })
            .unwrap();
        let submit = |relay: &mut DurableRelay, id: &str, text: &str| {
            let resp = relay.handle(mj_core::relay::RelayRequestEnvelope {
                request_id: id.into(),
                protocol_version: mj_core::relay::RELAY_PROTOCOL_VERSION,
                request: mj_core::relay::RelayRequest::Submit {
                    command_id: id.into(),
                    command: mj_core::relay::RelayCommand::Prompt {
                        prompt: vec![ContentBlock::Text(TextContent::new(text))],
                    },
                },
            });
            assert!(
                matches!(resp.body, mj_core::relay::RelayResponseBody::Ok { .. }),
                "{resp:?}"
            );
        };
        submit(locked, "agy-connected-first", "first");
        let claimed = locked.claim_pending_commands(true).unwrap();
        assert_eq!(claimed.len(), 1);
        submit(locked, "agy-connected-steer", "steer me");
        let claimed = locked.claim_pending_commands(true).unwrap();
        assert_eq!(claimed.len(), 1);
        assert_eq!(
            claimed[0]
                .steering_prompt
                .as_ref()
                .unwrap()
                .queued_command_id,
            "agy-connected-steer"
        );
        let drained = locked.drain_mailbox("PostToolBatch", None).unwrap();
        assert!(matches!(
            drained,
            mj_core::relay::RelayResponsePayload::MailboxDrained {
                lease_id: None,
                count: 0,
                ..
            }
        ));
    });
}

#[tokio::test]
async fn checkpoint_native_use_protocol_transfers_large_pending_context_at_cut() {
    async fn exchange(
        lines: &mut tokio::io::Lines<BufReader<tokio::net::unix::OwnedReadHalf>>,
        writer: &mut tokio::net::unix::OwnedWriteHalf,
        request: RelayRequest,
    ) -> RelayResponseEnvelope {
        let request = RelayRequestEnvelope {
            request_id: "context-test".into(),
            protocol_version: RELAY_PROTOCOL_VERSION,
            request,
        };
        let mut bytes = serde_json::to_vec(&request).unwrap();
        bytes.push(b'\n');
        writer.write_all(&bytes).await.unwrap();
        let line = tokio::time::timeout(crate::test_support::IO_TIMEOUT, lines.next_line())
            .await
            .unwrap()
            .unwrap()
            .unwrap();
        assert!(line.len() < mj_core::relay::MAX_FRAME_BYTES);
        serde_json::from_str(&line).unwrap()
    }

    let temp = tempfile::tempdir().unwrap();
    let durable = DurableRelay::open(temp.path(), SESSION_ID, "checkpoint-context").unwrap();
    let relay = Arc::new(RelayCell::new(durable));
    let (wake_tx, _wake_rx) = mpsc::channel(1);
    let (server, client) = tokio::net::UnixStream::pair().unwrap();
    let serving = mj_core::runtime::spawn(unix::serve_client(
        server,
        relay.clone(),
        wake_tx,
        test_credentials(),
        None,
        fatal_reports().0,
    ));
    let (reader, mut writer) = client.into_split();
    let mut lines = BufReader::new(reader).lines();
    let mut context = String::new();
    for index in 0..24 {
        // Each installation fits; together the hidden text exceeds a frame.
        let part = format!("{index}:") + &"漢🌍\"\\\n\u{1}".repeat(35_000);
        let command = RelayCommand::InstallPromptContext { text: part.clone() };
        assert!(
            serde_json::to_vec(&command).unwrap().len() < mj_core::relay::RELAY_COMMAND_BYTE_BUDGET
        );
        let installed = exchange(
            &mut lines,
            &mut writer,
            RelayRequest::Submit {
                command_id: format!("context-{index}"),
                command,
            },
        )
        .await;
        assert!(matches!(
            installed.body,
            RelayResponseBody::Ok {
                payload: RelayResponsePayload::Accepted { .. }
            }
        ));
        if !context.is_empty() {
            context.push_str("\n\n");
        }
        context.push_str(&part);
    }
    assert!(context.len() > mj_core::relay::MAX_FRAME_BYTES);
    let cut = relay
        .write(|relay| crate::relay::test_support::ready_checkpoint(relay, "context-barrier"))
        .await;
    let read = |barrier: &str, offset| RelayRequest::ReadCheckpointNativeUse {
        barrier_command_id: barrier.into(),
        cut: cut.clone(),
        pending_context_offset: offset,
    };
    let refused = exchange(&mut lines, &mut writer, read("wrong-barrier", None)).await;
    assert!(matches!(refused.body, RelayResponseBody::Error { .. }));
    let refused = exchange(&mut lines, &mut writer, read("context-barrier", Some(3))).await;
    assert!(
        matches!(refused.body, RelayResponseBody::Error { error } if error.code == RelayErrorCode::InvalidRequest)
    );

    let mut received = String::new();
    let mut offset = None;
    let mut pages = 0;
    loop {
        let response = exchange(&mut lines, &mut writer, read("context-barrier", offset)).await;
        if pages == 0 {
            let mut longer = response.clone();
            let RelayResponseBody::Ok {
                payload:
                    RelayResponsePayload::CheckpointNativeUse {
                        pending_prompt_context: Some(ref mut page),
                        next_context_offset: ref mut next,
                        ..
                    },
            } = longer.body
            else {
                panic!("expected first page")
            };
            let boundary = next.expect("context exceeds one frame") as usize;
            let ch = context[boundary..].chars().next().unwrap();
            page.push(ch);
            let following = boundary + ch.len_utf8();
            *next = (following < context.len()).then_some(following as u64);
            assert!(
                serde_json::to_vec(&longer).unwrap().len() + 1 > mj_core::relay::MAX_FRAME_BYTES
            );
        }
        let RelayResponseBody::Ok {
            payload:
                RelayResponsePayload::CheckpointNativeUse {
                    pending_prompt_context: Some(page),
                    next_context_offset,
                    ..
                },
        } = response.body
        else {
            panic!("unexpected checkpoint page: {:?}", response.body)
        };
        received.push_str(&page);
        pages += 1;
        match next_context_offset {
            Some(next) => {
                assert_eq!(next as usize, received.len());
                assert!(context.is_char_boundary(next as usize));
                offset = Some(next);
            }
            None => break,
        }
    }
    assert!(pages > 1);
    assert_eq!(received, context);

    // An eventless installation after the first page spoils the cut even
    // though the journal frontier can remain unchanged.
    let first = exchange(&mut lines, &mut writer, read("context-barrier", None)).await;
    let RelayResponseBody::Ok {
        payload:
            RelayResponsePayload::CheckpointNativeUse {
                next_context_offset: Some(next),
                ..
            },
    } = first.body
    else {
        panic!("expected first page")
    };
    let installed = exchange(
        &mut lines,
        &mut writer,
        RelayRequest::InstallPromptContext {
            text: "late context".into(),
        },
    )
    .await;
    assert!(matches!(installed.body, RelayResponseBody::Ok { .. }));
    let refused = exchange(&mut lines, &mut writer, read("context-barrier", Some(next))).await;
    assert!(matches!(refused.body, RelayResponseBody::Error { .. }));
    let refused = exchange(
        &mut lines,
        &mut writer,
        RelayRequest::Submit {
            command_id: "close-after-context-change".into(),
            command: RelayCommand::Close {
                barrier_command_id: "context-barrier".into(),
                expected: cut,
            },
        },
    )
    .await;
    assert!(matches!(refused.body, RelayResponseBody::Error { .. }));
    drop(writer);
    drop(lines);
    serving.await.unwrap().unwrap();
}

#[tokio::test]
async fn file_attachment_protocol_90_transfers_binary_and_dispatches_file_only_prompt() {
    use base64::{Engine as _, engine::general_purpose::STANDARD};
    use mj_core::attachment::{AttachmentStore, FileAttachmentRef};
    use mj_core::relay::RELAY_FILE_ATTACHMENT_PROTOCOL;

    let temp = tempfile::tempdir().unwrap();
    let relay_root = temp.path().join("relay");
    let relay = Arc::new(RelayCell::new(
        DurableRelay::open(&relay_root, SESSION_ID, "1.0.0").unwrap(),
    ));
    let (wake_tx, wake_rx) = mpsc::channel(1);
    let (server, client) = tokio::net::UnixStream::pair().unwrap();
    let serving = mj_core::runtime::spawn(unix::serve_client(
        server,
        relay.clone(),
        wake_tx,
        test_credentials(),
        None,
        fatal_reports().0,
    ));
    let (reader, mut writer) = client.into_split();
    let mut lines = BufReader::new(reader).lines();
    let mut exchange = async |protocol_version, request| {
        let envelope = RelayRequestEnvelope {
            request_id: "file-test".into(),
            protocol_version,
            request,
        };
        let mut encoded = serde_json::to_vec(&envelope).unwrap();
        encoded.push(b'\n');
        writer.write_all(&encoded).await.unwrap();
        let line = tokio::time::timeout(crate::test_support::IO_TIMEOUT, lines.next_line())
            .await
            .unwrap()
            .unwrap()
            .unwrap();
        serde_json::from_str::<RelayResponseEnvelope>(&line)
            .unwrap()
            .body
    };

    let bytes = (0..=255_u8).collect::<Vec<_>>().repeat(300);
    let reference =
        FileAttachmentRef::new(&bytes, "input.bin", "application/octet-stream".into()).unwrap();
    let requests = [
        RelayRequest::FileAttachmentPresent {
            reference: reference.clone(),
        },
        RelayRequest::InstallFileAttachment {
            reference: reference.clone(),
            data: STANDARD.encode(&bytes),
        },
        RelayRequest::ReadFileAttachment {
            reference: reference.clone(),
        },
        RelayRequest::Submit {
            command_id: "file-only".into(),
            command: RelayCommand::Prompt {
                prompt: vec![reference.content_block()],
            },
        },
    ];
    for request in &requests {
        assert!(matches!(
            exchange(RELAY_FILE_ATTACHMENT_PROTOCOL - 1, request.clone()).await,
            RelayResponseBody::Error { .. }
        ));
    }
    let [present, install, read, submit] = requests;
    let protocol = mj_core::relay::RELAY_PROTOCOL_VERSION;
    assert!(matches!(
        exchange(protocol, present.clone()).await,
        RelayResponseBody::Ok {
            payload: RelayResponsePayload::AttachmentPresent { present: false }
        }
    ));
    assert!(matches!(
        exchange(protocol, install).await,
        RelayResponseBody::Ok {
            payload: RelayResponsePayload::AttachmentInstalled
        }
    ));
    assert!(matches!(
        exchange(protocol, present).await,
        RelayResponseBody::Ok {
            payload: RelayResponsePayload::AttachmentPresent { present: true }
        }
    ));
    let RelayResponseBody::Ok {
        payload: RelayResponsePayload::AttachmentData { data },
    } = exchange(protocol, read).await
    else {
        panic!("expected downloaded file")
    };
    assert_eq!(STANDARD.decode(data).unwrap(), bytes);
    assert_eq!(relay.read(move |relay| relay.latest_ordinal()).await, 0);
    assert!(matches!(
        exchange(protocol, submit).await,
        RelayResponseBody::Ok {
            payload: RelayResponsePayload::Accepted { .. }
        }
    ));
    drop(writer);
    drop(lines);
    serving.await.unwrap().unwrap();

    let (event_tx, event_rx) = runtime_event_channel();
    let (command_tx, mut command_rx) = mpsc::channel(1);
    let coordinator =
        mj_core::runtime::spawn(run_relay_coordinator(relay, event_rx, wake_rx, command_tx));
    event_tx
        .send(RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    let CommandRequest::PromptAttachments {
        request_id,
        mut prompt,
        root,
    } = tokio::time::timeout(crate::test_support::IO_TIMEOUT, command_rx.recv())
        .await
        .unwrap()
        .unwrap()
    else {
        panic!("file-only prompt skipped attachment dispatch")
    };
    assert_eq!(request_id, "file-only");
    assert_eq!(root, relay_root);
    AttachmentStore::worker(&root).resolve(&mut prompt).unwrap();
    let path = root
        .join("attachments/files")
        .join(&reference.sha256[..16])
        .join("input.bin");
    let expected = format!(
        "Attached file: input.bin (application/octet-stream, 75.0 KiB) at {}",
        path.display()
    );
    assert_eq!(prompt, vec![ContentBlock::Text(TextContent::new(expected))]);
    assert_eq!(std::fs::read(path).unwrap(), bytes);

    event_tx.send(RuntimeEvent::Stopped).unwrap();
    drop(event_tx);
    coordinator.await.unwrap().unwrap();
}

#[test]
fn parked_move_launch_discards_old_queue_and_replays_without_discarding_new_work() {
    use mj_core::worker_launch::ParkedMoveLaunch;
    let root = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(root.path(), SESSION_ID, "1.0.0").unwrap();
    relay
        .record_observation(RelayObservation::CommandQueued {
            command_id: "old-queued-prompt".into(),
            command: prompt("old queued work"),
            created_at_ms: 1,
            insert_at_front: false,
        })
        .unwrap();
    let parked = ParkedMoveLaunch {
        operation_id: "discard-move".into(),
        discard_native_session_id: None,
        prompt_context: Some("source handoff".into()),
        discard_queued_prompts: true,
        quota_continuation: None,
    };
    drop(relay);
    let mut relay = DurableRelay::open_for_harness_with_parked_move(
        root.path(),
        SESSION_ID,
        "1.0.0",
        mj_core::config::HarnessKind::Codex,
        &[],
        Some(&parked),
    )
    .unwrap();
    let before = relay.latest_ordinal();
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());
    assert_eq!(relay.latest_ordinal(), before);
    assert_eq!(relay.operational_state().queued_prompts.len(), 1);
    let stored = crate::relay::db::inspect_read_only(root.path(), false)
        .unwrap()
        .unwrap()
        .0;
    assert!(stored.pending_prompt_context.is_none());
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "destination-thread".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    relay.complete_pending_parked_move().unwrap();
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());
    relay
        .record_observation(RelayObservation::CommandQueued {
            command_id: "new-queued-prompt".into(),
            command: prompt("new queued work"),
            created_at_ms: 1,
            insert_at_front: false,
        })
        .unwrap();
    drop(relay);
    let mut relay = DurableRelay::open_for_harness_with_parked_move(
        root.path(),
        SESSION_ID,
        "1.0.0",
        mj_core::config::HarnessKind::Codex,
        &[],
        Some(&parked),
    )
    .unwrap();
    relay.apply_parked_move_launch(&parked).unwrap();
    let claimed = relay.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command_id, "new-queued-prompt");
    assert_eq!(
        claimed[0].hidden_prompt_context.as_deref(),
        Some("source handoff")
    );
}

#[test]
fn parked_move_launch_queues_quota_first_with_handoff_and_replays_once() {
    use mj_core::worker_launch::{InitialWorkerCommand, ParkedMoveLaunch};
    let root = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(root.path(), SESSION_ID, "1.0.0").unwrap();
    relay
        .record_observation(RelayObservation::CommandQueued {
            command_id: "retained-prompt".into(),
            command: prompt("retained queued work"),
            created_at_ms: 1,
            insert_at_front: false,
        })
        .unwrap();
    relay
        .install_prompt_context("pre-existing context".into())
        .unwrap();
    let parked = ParkedMoveLaunch {
        operation_id: "quota-move".into(),
        discard_native_session_id: None,
        prompt_context: Some("source native prior handoff".into()),
        discard_queued_prompts: false,
        quota_continuation: Some(InitialWorkerCommand {
            command_id: "quota-continuation".into(),
            command: prompt("continue"),
            optional: false,
        }),
    };
    drop(relay);
    let relay = DurableRelay::open_for_harness_with_parked_move(
        root.path(),
        SESSION_ID,
        "1.0.0",
        mj_core::config::HarnessKind::Codex,
        &[],
        Some(&parked),
    )
    .unwrap();
    assert_eq!(
        relay.operational_state().queued_prompts[0].command_id,
        "retained-prompt"
    );
    drop(relay);
    let stored = crate::relay::db::inspect_read_only(root.path(), false)
        .unwrap()
        .unwrap()
        .0;
    assert_eq!(
        stored.pending_prompt_context.as_ref().unwrap().text,
        "pre-existing context"
    );
    let mut relay = DurableRelay::open_for_harness_with_parked_move(
        root.path(),
        SESSION_ID,
        "1.0.0",
        mj_core::config::HarnessKind::Codex,
        &[],
        Some(&parked),
    )
    .unwrap();
    assert!(
        relay
            .claim_pending_commands_up_to(true, 1)
            .unwrap()
            .is_empty()
    );
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "destination-thread".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    relay.complete_pending_parked_move().unwrap();
    relay.complete_pending_parked_move().unwrap();
    drop(relay);
    let stored = crate::relay::db::inspect_read_only(root.path(), false)
        .unwrap()
        .unwrap()
        .0;
    assert!(
        stored
            .handled_commands
            .contains_key("parked-move:quota-move")
    );
    assert_eq!(
        stored.frozen_prompt_contexts["quota-continuation"],
        "pre-existing context\n\nsource native prior handoff"
    );
    let mut relay = DurableRelay::open_for_harness_with_parked_move(
        root.path(),
        SESSION_ID,
        "1.0.0",
        mj_core::config::HarnessKind::Codex,
        &[],
        Some(&parked),
    )
    .unwrap();
    let claimed = relay.claim_pending_commands_up_to(true, 1).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command_id, "quota-continuation");
    assert_eq!(
        claimed[0].hidden_prompt_context.as_deref(),
        Some("pre-existing context\n\nsource native prior handoff")
    );
    relay
        .record_command_completed(
            "quota-continuation",
            mj_core::relay::RelayCommandOutcome::Prompt {
                work_facts: None,
                diagnostic: None,
                stop_reason: "end_turn".into(),
                usage: None,
            },
        )
        .unwrap();
    relay
        .record_observation(RelayObservation::CommandQueued {
            command_id: "later-queued-prompt".into(),
            command: prompt("later work"),
            created_at_ms: 1,
            insert_at_front: false,
        })
        .unwrap();
    drop(relay);
    let mut relay = DurableRelay::open_for_harness_with_parked_move(
        root.path(),
        SESSION_ID,
        "1.0.0",
        mj_core::config::HarnessKind::Codex,
        &[],
        Some(&parked),
    )
    .unwrap();
    relay.apply_parked_move_launch(&parked).unwrap();
    let claimed = relay.claim_pending_commands_up_to(true, 1).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command_id, "retained-prompt");
    assert_eq!(claimed[0].hidden_prompt_context, None);
}

#[test]
fn parked_move_launch_waits_for_session_started_runtime_event() {
    use mj_core::worker_launch::ParkedMoveLaunch;
    let root = tempfile::tempdir().unwrap();
    let mut source = DurableRelay::open(root.path(), SESSION_ID, "1.0.0").unwrap();
    source
        .record_observation(RelayObservation::CommandQueued {
            command_id: "source-queued-prompt".into(),
            command: prompt("source queued input"),
            created_at_ms: 1,
            insert_at_front: false,
        })
        .unwrap();
    let frontier = (source.latest_ordinal(), source.latest_digest().to_owned());
    drop(source);
    let parked = ParkedMoveLaunch {
        operation_id: "destination-ready".into(),
        discard_native_session_id: None,
        prompt_context: Some("destination handoff".into()),
        discard_queued_prompts: true,
        quota_continuation: None,
    };
    let mut boot = DurableRelay::open_for_harness_with_parked_move(
        root.path(),
        SESSION_ID,
        "1.0.0",
        mj_core::config::HarnessKind::Codex,
        &[],
        Some(&parked),
    )
    .unwrap();
    assert_eq!(
        (boot.latest_ordinal(), boot.latest_digest().to_owned()),
        frontier
    );
    assert!(boot.claim_pending_commands(true).unwrap().is_empty());
    let relay = Arc::new(RelayCell::new(boot));
    unix::record_runtime_event(
        &relay,
        &mut BTreeMap::new(),
        RuntimeEvent::SessionStarted {
            native_session_id: "destination-thread".into(),
            resumed: false,
            execution_mode: None,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        },
    )
    .unwrap();
    let (ready_state, no_pending) = relay.write_blocking(move |ready| {
        (
            ready.operational_state(),
            ready.claim_pending_commands(true).unwrap().is_empty(),
        )
    });
    assert!(ready_state.queued_prompts.is_empty());
    assert!(no_pending);
    drop(relay);
    let reopened = DurableRelay::open(root.path(), SESSION_ID, "1.0.0").unwrap();
    crate::relay::test_support::export_legacy_root(reopened);
    let stored: mj_core::relay::RelaySnapshot = serde_json::from_slice(
        &std::fs::read(root.path().join(mj_core::relay::RELAY_STATE_FILE)).unwrap(),
    )
    .unwrap();
    assert!(
        stored
            .handled_commands
            .contains_key("parked-move:destination-ready")
    );
    assert_eq!(
        stored.pending_prompt_context.unwrap().text,
        "destination handoff"
    );
}

#[test]
fn parked_move_launch_context_and_marker_survive_snapshot_failure_atomically() {
    use mj_core::worker_launch::ParkedMoveLaunch;
    let root = tempfile::tempdir().unwrap();
    let mut source = DurableRelay::open(root.path(), SESSION_ID, "1.0.0").unwrap();
    source
        .install_prompt_context("earlier context".into())
        .unwrap();
    drop(source);
    let parked = ParkedMoveLaunch {
        operation_id: "atomic-context".into(),
        discard_native_session_id: None,
        prompt_context: Some("new handoff".into()),
        discard_queued_prompts: false,
        quota_continuation: None,
    };
    let mut relay = DurableRelay::open_for_harness_with_parked_move(
        root.path(),
        SESSION_ID,
        "1.0.0",
        mj_core::config::HarnessKind::Codex,
        &[],
        Some(&parked),
    )
    .unwrap();
    relay.begin_pending_parked_move().unwrap();
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "destination-thread".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    relay.inject_commit_write_fault();
    assert!(relay.complete_pending_parked_move().is_err());
    drop(relay);
    let before = crate::relay::db::inspect_read_only(root.path(), false)
        .unwrap()
        .unwrap()
        .0;
    assert!(
        !before
            .handled_commands
            .contains_key("parked-move:atomic-context")
    );
    assert_eq!(
        before.pending_prompt_context.unwrap().text,
        "earlier context"
    );
    let mut relay = DurableRelay::open_for_harness_with_parked_move(
        root.path(),
        SESSION_ID,
        "1.0.0",
        mj_core::config::HarnessKind::Codex,
        &[],
        Some(&parked),
    )
    .unwrap();
    relay.complete_pending_parked_move().unwrap();
    drop(relay);
    let after = crate::relay::db::inspect_read_only(root.path(), false)
        .unwrap()
        .unwrap()
        .0;
    assert!(
        after
            .handled_commands
            .contains_key("parked-move:atomic-context")
    );
    assert_eq!(
        after.pending_prompt_context.unwrap().text,
        "earlier context\n\nnew handoff"
    );
    let mut relay = DurableRelay::open_for_harness_with_parked_move(
        root.path(),
        SESSION_ID,
        "1.0.0",
        mj_core::config::HarnessKind::Codex,
        &[],
        Some(&parked),
    )
    .unwrap();
    relay.complete_pending_parked_move().unwrap();
    drop(relay);
    let replayed = crate::relay::db::inspect_read_only(root.path(), false)
        .unwrap()
        .unwrap()
        .0;
    assert_eq!(
        replayed.pending_prompt_context.unwrap().text,
        "earlier context\n\nnew handoff"
    );
}

#[test]
fn parked_move_launch_failed_prefix_retains_destination_ownership_and_recovers() {
    use mj_core::worker_launch::{InitialWorkerCommand, ParkedMoveLaunch};
    let root = tempfile::tempdir().unwrap();
    let mut source = DurableRelay::open(root.path(), SESSION_ID, "1.0.0").unwrap();
    source
        .record_observation(RelayObservation::CommandQueued {
            command_id: "source-queued-input".into(),
            command: prompt("source queued input"),
            created_at_ms: 1,
            insert_at_front: false,
        })
        .unwrap();
    source
        .install_prompt_context("source context".into())
        .unwrap();
    drop(source);
    let parked = ParkedMoveLaunch {
        operation_id: "failed-prefix".into(),
        discard_native_session_id: None,
        prompt_context: Some("destination handoff".into()),
        discard_queued_prompts: true,
        quota_continuation: Some(InitialWorkerCommand {
            command_id: "recover-quota-prompt".into(),
            command: prompt("continue"),
            optional: false,
        }),
    };
    let mut relay = DurableRelay::open_for_harness_with_parked_move(
        root.path(),
        SESSION_ID,
        "1.0.0",
        mj_core::config::HarnessKind::Codex,
        &[],
        Some(&parked),
    )
    .unwrap();
    relay.begin_pending_parked_move().unwrap();
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "destination-thread".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    relay.inject_commit_write_fault();
    assert!(relay.complete_pending_parked_move().is_err());
    drop(relay);
    let before = crate::relay::db::inspect_read_only(root.path(), false)
        .unwrap()
        .unwrap()
        .0;
    assert!(
        before
            .handled_commands
            .contains_key("parked-move-started:failed-prefix")
    );
    assert!(
        !before
            .handled_commands
            .contains_key("parked-move:failed-prefix")
    );
    assert_eq!(
        before.pending_prompt_context.unwrap().text,
        "source context"
    );

    let mut destination = DurableRelay::open_for_harness_with_parked_move(
        root.path(),
        SESSION_ID,
        "1.0.0",
        mj_core::config::HarnessKind::Codex,
        &[],
        Some(&parked),
    )
    .unwrap();
    assert!(destination.claim_pending_commands(true).unwrap().is_empty());
    destination.complete_pending_parked_move().unwrap();
    drop(destination);
    let completed = crate::relay::db::inspect_read_only(root.path(), false)
        .unwrap()
        .unwrap()
        .0;
    assert!(
        completed
            .handled_commands
            .contains_key("parked-move-started:failed-prefix")
    );
    assert!(
        completed
            .handled_commands
            .contains_key("parked-move:failed-prefix")
    );
    assert_eq!(
        completed.frozen_prompt_contexts["recover-quota-prompt"],
        "source context\n\ndestination handoff"
    );
    let mut destination = DurableRelay::open_for_harness_with_parked_move(
        root.path(),
        SESSION_ID,
        "1.0.0",
        mj_core::config::HarnessKind::Codex,
        &[],
        Some(&parked),
    )
    .unwrap();
    destination.complete_pending_parked_move().unwrap();
    let claimed = destination.claim_pending_commands(true).unwrap();
    assert_eq!(claimed.len(), 1);
    assert_eq!(claimed[0].command_id, "recover-quota-prompt");
    assert_eq!(
        claimed[0].hidden_prompt_context.as_deref(),
        Some("source context\n\ndestination handoff")
    );
}

#[test]
fn parked_move_launch_started_receipt_failure_prevents_destination_identity() {
    use mj_core::worker_launch::ParkedMoveLaunch;
    let root = tempfile::tempdir().unwrap();
    let parked = ParkedMoveLaunch {
        operation_id: "failed-start-receipt".into(),
        discard_native_session_id: None,
        prompt_context: None,
        discard_queued_prompts: false,
        quota_continuation: None,
    };
    let boot = DurableRelay::open_for_harness_with_parked_move(
        root.path(),
        SESSION_ID,
        "1.0.0",
        mj_core::config::HarnessKind::Codex,
        &[],
        Some(&parked),
    )
    .unwrap();
    let frontier = boot.latest_ordinal();
    let relay = Arc::new(RelayCell::new(boot));
    relay.write_blocking(|boot| boot.inject_commit_write_fault());
    assert!(
        unix::record_runtime_event(
            &relay,
            &mut BTreeMap::new(),
            RuntimeEvent::SessionStarted {
                native_session_id: "must-not-be-recorded".into(),
                resumed: false,
                execution_mode: None,
                native_continuity_lost: false,
                replaced_unused_native_session_id: None,
            }
        )
        .is_err()
    );
    let (latest_ordinal, native_session_id) = relay.read_blocking(move |boot| {
        (
            boot.latest_ordinal(),
            boot.operational_state().native_session_id,
        )
    });
    assert_eq!(latest_ordinal, frontier);
    assert_eq!(native_session_id, None);
}

// Hard-won: d3fd6f01e: quota-failed mailbox wake lost its peer message.
#[test]
fn quota_failed_wake_replays_actual_input_once_across_retries_and_restart() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: vec![],
        })
        .unwrap();
    submit(
        &mut relay,
        "deliver-peer-message",
        RelayCommand::DeliverMailboxEvent {
            event: mj_core::mailbox::MailboxEvent {
                key: "peer-message-key".into(),
                source: "peer".into(),
                wake: true,
                created_at_ms: 1,
                body: mj_core::mailbox::MailboxEventBody::PlainText {
                    text: "peer task: review the migration".into(),
                },
            },
        },
    );
    let wake = relay.claim_pending_commands(true).unwrap().remove(0);
    assert!(matches!(wake.command, RelayCommand::MailboxWake { .. }));
    let finish = |relay: &mut DurableRelay, id: &str, stop: &str| {
        relay
            .record_command_completed(
                id,
                mj_core::relay::RelayCommandOutcome::Prompt {
                    stop_reason: stop.into(),
                    usage: None,
                    work_facts: None,
                    diagnostic: None,
                },
            )
            .unwrap();
    };
    finish(
        &mut relay,
        &wake.command_id,
        mj_core::diagnostic::QUOTA_STOP_REASON,
    );
    assert!(
        relay
            .operational_state()
            .undelivered_mailbox_event_keys
            .is_empty()
    );
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());
    drop(relay);
    let mut relay = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: vec![],
        })
        .unwrap();
    for (id, command) in [
        ("compact-command", "/compact"),
        ("slash-command", "/review"),
    ] {
        submit(&mut relay, id, prompt(command));
        let claimed = relay.claim_pending_commands(true).unwrap().remove(0);
        let Some(CommandRequest::Prompt { prompt, .. }) = unix::acp_command(&claimed) else {
            panic!("not a prompt")
        };
        assert!(
            !serde_json::to_string(&prompt)
                .unwrap()
                .contains("peer task")
        );
        finish(&mut relay, id, "end_turn");
    }
    submit(
        &mut relay,
        "quota-retry-first",
        RelayCommand::Prompt {
            prompt: mj_core::continuation::prompt_blocks(),
        },
    );
    let first = relay.claim_pending_commands(true).unwrap().remove(0);
    let Some(CommandRequest::Prompt { prompt, .. }) = unix::acp_command(&first) else {
        panic!("not a prompt")
    };
    assert_eq!(
        serde_json::to_string(&prompt)
            .unwrap()
            .matches("peer task")
            .count(),
        1
    );
    finish(
        &mut relay,
        &first.command_id,
        mj_core::diagnostic::QUOTA_STOP_REASON,
    );
    submit(
        &mut relay,
        "quota-retry-second",
        RelayCommand::Prompt {
            prompt: mj_core::continuation::prompt_blocks(),
        },
    );
    let second = relay.claim_pending_commands(true).unwrap().remove(0);
    let Some(CommandRequest::Prompt { prompt, .. }) = unix::acp_command(&second) else {
        panic!("not a prompt")
    };
    assert_eq!(
        serde_json::to_string(&prompt)
            .unwrap()
            .matches("peer task")
            .count(),
        1
    );
    relay
        .record_command_interrupted(
            &second.command_id,
            mj_core::event_outcome::OutcomeReason::WorkerRestarted,
            "test restart",
        )
        .unwrap();
    drop(relay);
    let mut relay = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: vec![],
        })
        .unwrap();
    let recovered = relay.claim_pending_commands(true).unwrap().remove(0);
    let Some(CommandRequest::Prompt { prompt, .. }) = unix::acp_command(&recovered) else {
        panic!("not a prompt")
    };
    assert_eq!(
        serde_json::to_string(&prompt)
            .unwrap()
            .matches("peer task")
            .count(),
        1
    );
    finish(&mut relay, &recovered.command_id, "end_turn");
    assert!(
        relay
            .operational_state()
            .undelivered_mailbox_event_keys
            .is_empty()
    );
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());

    // An interruption or rejection returns its claim to the next prompt.
    for rejected in [false, true] {
        let root = tempfile::tempdir().unwrap();
        let mut relay = DurableRelay::open(root.path(), SESSION_ID, "1.0.0").unwrap();
        relay
            .record_observation(RelayObservation::SessionConfigured {
                config_options: vec![],
            })
            .unwrap();
        submit(
            &mut relay,
            "quota-original",
            self::prompt("original interrupted input"),
        );
        relay.claim_pending_commands(true).unwrap();
        finish(
            &mut relay,
            "quota-original",
            mj_core::diagnostic::QUOTA_STOP_REASON,
        );
        submit(
            &mut relay,
            "quota-retry-interrupted",
            self::prompt("recovery"),
        );
        relay.claim_pending_commands(true).unwrap();
        if rejected {
            relay
                .record_command_rejected(
                    "quota-retry-interrupted",
                    mj_core::event_outcome::OutcomeReason::RuntimeFailure,
                    "refused",
                )
                .unwrap();
        } else {
            relay
                .record_command_interrupted(
                    "quota-retry-interrupted",
                    mj_core::event_outcome::OutcomeReason::RuntimeFailure,
                    "interrupted",
                )
                .unwrap();
        }
        submit(&mut relay, "next-after-interruption", self::prompt("next"));
        let next = relay.claim_pending_commands(true).unwrap().remove(0);
        let Some(CommandRequest::Prompt { prompt, .. }) = unix::acp_command(&next) else {
            panic!("not a prompt")
        };
        assert_eq!(
            serde_json::to_string(&prompt)
                .unwrap()
                .matches("original interrupted input")
                .count(),
            1
        );
    }

    // Hard-won: 74e095a3a: an authentication refusal dropped the quota replay.
    for is_auth in [true, false] {
        let root = tempfile::tempdir().unwrap();
        let mut relay = DurableRelay::open(root.path(), SESSION_ID, "1.0.0").unwrap();
        relay
            .record_observation(RelayObservation::SessionConfigured {
                config_options: vec![],
            })
            .unwrap();
        submit(
            &mut relay,
            "auth-source",
            self::prompt("quota input before move"),
        );
        relay.claim_pending_commands(true).unwrap();
        finish(
            &mut relay,
            "auth-source",
            mj_core::diagnostic::QUOTA_STOP_REASON,
        );
        submit(
            &mut relay,
            "quota-retry-move-auth",
            RelayCommand::Prompt {
                prompt: mj_core::continuation::prompt_blocks(),
            },
        );
        relay.claim_pending_commands(true).unwrap();
        let diagnostic = if is_auth {
            mj_core::diagnostic::TurnDiagnostic::from_acp(
                &agent_client_protocol::Error::auth_required(),
            )
        } else {
            mj_core::diagnostic::TurnDiagnostic {
                message: "context too long".into(),
                code: None,
                http_status: None,
                reset_at: None,
                retry_after_seconds: None,
                login_fingerprint: None,
            }
        };
        relay
            .record_command_completed(
                "quota-retry-move-auth",
                mj_core::relay::RelayCommandOutcome::Prompt {
                    stop_reason: "error".into(),
                    diagnostic: Some(diagnostic.clone()),
                    usage: None,
                    work_facts: None,
                },
            )
            .unwrap();
        if is_auth {
            submit(
                &mut relay,
                "auth-retry-1",
                RelayCommand::Prompt {
                    prompt: mj_core::continuation::prompt_blocks(),
                },
            );
            relay.claim_pending_commands(true).unwrap();
            relay
                .record_command_completed(
                    "auth-retry-1",
                    mj_core::relay::RelayCommandOutcome::Prompt {
                        stop_reason: "error".into(),
                        diagnostic: Some(diagnostic),
                        usage: None,
                        work_facts: None,
                    },
                )
                .unwrap();
        }
        submit(
            &mut relay,
            "after-auth-result",
            self::prompt("next user request"),
        );
        let next = relay.claim_pending_commands(true).unwrap().remove(0);
        let Some(CommandRequest::Prompt { prompt, .. }) = unix::acp_command(&next) else {
            panic!("not a prompt")
        };
        let text = serde_json::to_string(&prompt).unwrap();
        assert_eq!(
            text.matches("quota input before move").count(),
            usize::from(is_auth)
        );
        if is_auth {
            assert!(text.contains(mj_core::continuation::QUOTA_REPLAY_NOTE));
        }
        assert!(!text.contains(mj_core::continuation::PROMPT));
    }

    // Removing a queued restart continuation returns the input it inherited.
    let root = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(root.path(), SESSION_ID, "1.0.0").unwrap();
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: vec![],
        })
        .unwrap();
    submit(
        &mut relay,
        "removed-original",
        self::prompt("input of removed continuation"),
    );
    relay.claim_pending_commands(true).unwrap();
    finish(
        &mut relay,
        "removed-original",
        mj_core::diagnostic::QUOTA_STOP_REASON,
    );
    relay
        .install_prompt_context("frozen handoff to preserve".into())
        .unwrap();
    submit(&mut relay, "removed-retry", self::prompt("recovery"));
    relay.claim_pending_commands(true).unwrap();
    relay.set_acp_ready(false);
    relay
        .record_command_interrupted(
            "removed-retry",
            mj_core::event_outcome::OutcomeReason::WorkerRestarted,
            "restart",
        )
        .unwrap();
    let queued = relay.operational_state().queued_prompts[0]
        .command_id
        .clone();
    relay
        .install_prompt_context("later pending handoff".into())
        .unwrap();
    // Hard-won: 9d5826acf: queue removal discarded the restart's frozen context.
    submit(
        &mut relay,
        "remove-recovery",
        RelayCommand::RemoveQueuedPrompt {
            queued_command_id: queued,
        },
    );
    relay.set_acp_ready(true);
    submit(&mut relay, "after-removal", self::prompt("next"));
    let next = relay.claim_pending_commands(true).unwrap().remove(0);
    let Some(CommandRequest::Prompt { prompt, .. }) = unix::acp_command(&next) else {
        panic!("not a prompt")
    };
    let dispatched = serde_json::to_string(&prompt).unwrap();
    assert_eq!(
        dispatched.matches("input of removed continuation").count(),
        1
    );
    assert_eq!(dispatched.matches("frozen handoff to preserve").count(), 1);
    assert!(
        dispatched.find("frozen handoff to preserve").unwrap()
            < dispatched.find("later pending handoff").unwrap()
    );

    // A quota failure in a restart continuation retains its original payload.
    let root = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(root.path(), SESSION_ID, "1.0.0").unwrap();
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: vec![],
        })
        .unwrap();
    submit(
        &mut relay,
        "restart-original",
        self::prompt("original restart payload"),
    );
    relay.claim_pending_commands(true).unwrap();
    relay
        .record_command_interrupted(
            "restart-original",
            mj_core::event_outcome::OutcomeReason::WorkerRestarted,
            "restart",
        )
        .unwrap();
    let resumed = relay.claim_pending_commands(true).unwrap().remove(0);
    finish(
        &mut relay,
        &resumed.command_id,
        mj_core::diagnostic::QUOTA_STOP_REASON,
    );
    submit(&mut relay, "after-restart-quota", self::prompt("continue"));
    let next = relay.claim_pending_commands(true).unwrap().remove(0);
    let Some(CommandRequest::Prompt { prompt, .. }) = unix::acp_command(&next) else {
        panic!("not a prompt")
    };
    let text = serde_json::to_string(&prompt).unwrap();
    assert_eq!(text.matches("original restart payload").count(), 1);
    assert!(!text.contains(mj_core::continuation::RESTART_RECOVERY_NOTE));

    // Clearing the context retires quota input along with the conversation.
    let root = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(root.path(), SESSION_ID, "1.0.0").unwrap();
    relay.set_turn_verdict_harness(mj_core::config::HarnessKind::Codex);
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: "original".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    relay.mark_native_session_used().unwrap();
    submit(
        &mut relay,
        "pre-clear-prompt",
        self::prompt("obsolete quota input"),
    );
    relay.claim_pending_commands(true).unwrap();
    finish(
        &mut relay,
        "pre-clear-prompt",
        mj_core::diagnostic::QUOTA_STOP_REASON,
    );
    submit(&mut relay, "clear-conversation", self::prompt("/clear"));
    relay.claim_pending_commands(true).unwrap();
    relay
        .record_command_completed(
            "clear-conversation",
            mj_core::relay::RelayCommandOutcome::ContextCleared {
                native_session_id: "new".into(),
                memory: None,
            },
        )
        .unwrap();
    submit(&mut relay, "post-clear-prompt", self::prompt("new request"));
    let next = relay.claim_pending_commands(true).unwrap().remove(0);
    let Some(CommandRequest::Prompt { prompt, .. }) = unix::acp_command(&next) else {
        panic!("not a prompt")
    };
    assert!(
        !serde_json::to_string(&prompt)
            .unwrap()
            .contains("obsolete quota input")
    );

    // Each confirmed ACP steer joins the receiving turn's retained input in order.
    let root = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(root.path(), SESSION_ID, "1.0.0").unwrap();
    relay.set_steering_supported(Some(true));
    relay.set_automatic_steering(true);
    submit(&mut relay, "steer-receiver", self::prompt("original task"));
    relay.claim_pending_commands(true).unwrap();
    for (id, message) in [
        ("steer-first", "first correction"),
        ("steer-second", "second correction"),
    ] {
        submit(&mut relay, id, self::prompt(message));
        let steer = relay.claim_pending_commands(true).unwrap().remove(0);
        assert!(matches!(steer.command, RelayCommand::Steer { .. }));
        relay
            .record_command_completed(
                &steer.command_id,
                mj_core::relay::RelayCommandOutcome::Steered {
                    queued_command_id: id.into(),
                },
            )
            .unwrap();
    }
    relay
        .record_command_interrupted(
            "steer-receiver",
            mj_core::event_outcome::OutcomeReason::WorkerRestarted,
            "restart",
        )
        .unwrap();
    relay.set_acp_ready(true);
    let resumed = relay.claim_pending_commands(true).unwrap().remove(0);
    finish(
        &mut relay,
        &resumed.command_id,
        mj_core::diagnostic::QUOTA_STOP_REASON,
    );
    submit(&mut relay, "after-steered-quota", self::prompt("continue"));
    let next = relay.claim_pending_commands(true).unwrap().remove(0);
    let Some(CommandRequest::Prompt { prompt, .. }) = unix::acp_command(&next) else {
        panic!("not a prompt")
    };
    let text = serde_json::to_string(&prompt).unwrap();
    let a = text.find("original task").unwrap();
    let b = text.find("first correction").unwrap();
    let c = text.find("second correction").unwrap();
    assert!(a < b && b < c);
    assert_eq!(text.matches("first correction").count(), 1);
    assert_eq!(text.matches("second correction").count(), 1);

    // A legacy Cancel can be acknowledged after its receiving prompt hits quota.
    let root = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(root.path(), SESSION_ID, "1.0.0").unwrap();
    relay.set_steering_supported(Some(true));
    submit(
        &mut relay,
        "legacy-steer-receiver",
        self::prompt("legacy original"),
    );
    relay.claim_pending_commands(true).unwrap();
    submit(
        &mut relay,
        "legacy-steer-queued",
        self::prompt("late correction"),
    );
    submit(&mut relay, "legacy-cancel", RelayCommand::Cancel);
    let cancel = relay.claim_pending_commands(true).unwrap().remove(0);
    assert!(matches!(cancel.command, RelayCommand::Cancel));
    assert_eq!(
        cancel.steering_prompt.as_ref().unwrap().queued_command_id,
        "legacy-steer-queued"
    );
    // Hard-won: 9d5826acf: a late legacy steer acknowledgement lost its receiver.
    finish(
        &mut relay,
        "legacy-steer-receiver",
        mj_core::diagnostic::QUOTA_STOP_REASON,
    );
    relay
        .record_command_completed(
            "legacy-cancel",
            mj_core::relay::RelayCommandOutcome::Steered {
                queued_command_id: "legacy-steer-queued".into(),
            },
        )
        .unwrap();
    submit(
        &mut relay,
        "after-late-cancel-steer",
        self::prompt("continue"),
    );
    let next = relay.claim_pending_commands(true).unwrap().remove(0);
    let Some(CommandRequest::Prompt { prompt, .. }) = unix::acp_command(&next) else {
        panic!("not a prompt")
    };
    let text = serde_json::to_string(&prompt).unwrap();
    assert_eq!(text.matches("legacy original").count(), 1);
    assert_eq!(text.matches("late correction").count(), 1);
    assert!(text.find("legacy original").unwrap() < text.find("late correction").unwrap());

    // A failed receiving turn returns confirmed steers for the next prompt.
    let root = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(root.path(), SESSION_ID, "1.0.0").unwrap();
    relay.set_steering_supported(Some(true));
    relay.set_automatic_steering(true);
    submit(&mut relay, "failed-steer-receiver", self::prompt("work"));
    relay.claim_pending_commands(true).unwrap();
    submit(
        &mut relay,
        "failed-steer-input",
        self::prompt("preserve injected input"),
    );
    let steer = relay.claim_pending_commands(true).unwrap().remove(0);
    relay
        .record_command_completed(
            &steer.command_id,
            mj_core::relay::RelayCommandOutcome::Steered {
                queued_command_id: "failed-steer-input".into(),
            },
        )
        .unwrap();
    relay
        .record_command_interrupted(
            "failed-steer-receiver",
            mj_core::event_outcome::OutcomeReason::RuntimeFailure,
            "interrupted",
        )
        .unwrap();
    submit(&mut relay, "after-failed-steer", self::prompt("continue"));
    let next = relay.claim_pending_commands(true).unwrap().remove(0);
    let Some(CommandRequest::Prompt { prompt, .. }) = unix::acp_command(&next) else {
        panic!("not a prompt")
    };
    assert_eq!(
        serde_json::to_string(&prompt)
            .unwrap()
            .matches("preserve injected input")
            .count(),
        1
    );

    // Claude's hook acknowledges the same ownership transfer.
    let root = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open_for_harness(
        root.path(),
        SESSION_ID,
        "1.0.0",
        mj_core::config::HarnessKind::Claude,
        &[],
    )
    .unwrap();
    relay.set_turn_verdict_harness(mj_core::config::HarnessKind::Claude);
    relay.set_steering_delivery_mode(mj_core::config::HarnessKind::Claude, true);
    relay.set_automatic_steering(true);
    submit(&mut relay, "hook-receiver", self::prompt("hook original"));
    relay.claim_pending_commands(true).unwrap();
    submit(
        &mut relay,
        "hook-correction",
        self::prompt("hook correction"),
    );
    assert!(relay.claim_pending_commands(true).unwrap().is_empty());
    let RelayResponsePayload::MailboxDrained {
        lease_id: Some(lease),
        ..
    } = relay.drain_mailbox("PostToolBatch", None).unwrap()
    else {
        panic!("no hook steering lease")
    };
    let ack = relay.handle(RelayRequestEnvelope {
        request_id: "hook-ack".into(),
        protocol_version: RELAY_PROTOCOL_VERSION,
        request: RelayRequest::AckMailbox { lease_id: lease },
    });
    assert!(matches!(ack.body, RelayResponseBody::Ok { .. }));
    finish(
        &mut relay,
        "hook-receiver",
        mj_core::diagnostic::QUOTA_STOP_REASON,
    );
    submit(&mut relay, "after-hook-quota", self::prompt("continue"));
    let next = relay.claim_pending_commands(true).unwrap().remove(0);
    let Some(CommandRequest::Prompt { prompt, .. }) = unix::acp_command(&next) else {
        panic!("not a prompt")
    };
    let text = serde_json::to_string(&prompt).unwrap();
    assert!(text.find("hook original").unwrap() < text.find("hook correction").unwrap());
    assert_eq!(text.matches("hook correction").count(), 1);
}

#[test]
fn quota_replay_preserves_hidden_context_and_user_blocks_in_dispatch_order() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: vec![],
        })
        .unwrap();
    let installed = relay.handle(RelayRequestEnvelope {
        request_id: "install-context".into(),
        protocol_version: RELAY_PROTOCOL_VERSION,
        request: RelayRequest::InstallPromptContext {
            text: "hidden handoff".into(),
        },
    });
    assert!(matches!(installed.body, RelayResponseBody::Ok { .. }));
    submit(
        &mut relay,
        "deliver-context",
        RelayCommand::DeliverMailboxEvent {
            event: mj_core::mailbox::MailboxEvent {
                key: "pending-context".into(),
                source: "peer".into(),
                wake: false,
                created_at_ms: 1,
                body: mj_core::mailbox::MailboxEventBody::PlainText {
                    text: "hidden peer message".into(),
                },
            },
        },
    );
    submit(
        &mut relay,
        "user-prompt",
        prompt("explicit user instruction"),
    );
    let original = relay.claim_pending_commands(true).unwrap().remove(0);
    let Some(CommandRequest::Prompt {
        prompt: original_prompt,
        ..
    }) = unix::acp_command(&original)
    else {
        panic!("not a prompt")
    };
    relay
        .record_command_completed(
            "user-prompt",
            mj_core::relay::RelayCommandOutcome::Prompt {
                stop_reason: mj_core::diagnostic::QUOTA_STOP_REASON.into(),
                usage: None,
                work_facts: None,
                diagnostic: None,
            },
        )
        .unwrap();
    submit(
        &mut relay,
        "quota-retry-prompt",
        RelayCommand::Prompt {
            prompt: mj_core::continuation::prompt_blocks(),
        },
    );
    let replay = relay.claim_pending_commands(true).unwrap().remove(0);
    let Some(CommandRequest::Prompt {
        prompt: replay_prompt,
        ..
    }) = unix::acp_command(&replay)
    else {
        panic!("not a prompt")
    };
    assert_eq!(
        &replay_prompt[1..1 + original_prompt.len()],
        original_prompt
    );
    let text = serde_json::to_string(&replay_prompt).unwrap();
    assert_eq!(text.matches("hidden handoff").count(), 1);
    assert_eq!(text.matches("hidden peer message").count(), 1);
    assert_eq!(text.matches("explicit user instruction").count(), 1);
}

#[test]
fn prompt_context_arriving_after_start_waits_for_next_turn_and_replays() {
    let temp = tempfile::tempdir().unwrap();
    let mut relay = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: vec![],
        })
        .unwrap();
    submit(&mut relay, "started-prompt", prompt("first"));
    submit(
        &mut relay,
        "late-shell",
        RelayCommand::RunUserShell {
            command: "printf late".into(),
        },
    );
    assert_eq!(
        relay.claim_pending_user_shell_commands_up_to(1).unwrap()[0].command_id,
        "late-shell"
    );
    relay
        .record_command_completed(
            "late-shell",
            mj_core::relay::RelayCommandOutcome::UserShell {
                result: mj_core::relay::UserShellResult {
                    command: "printf late".into(),
                    stdout: "late hidden input".into(),
                    stderr: String::new(),
                    stdout_truncated: false,
                    stderr_truncated: false,
                    exit_code: Some(0),
                    signal: None,
                    duration_ms: 1,
                    status: mj_core::relay::UserShellStatus::Exited,
                    error: None,
                },
            },
        )
        .unwrap();
    let first = relay.claim_pending_commands(true).unwrap().remove(0);
    let Some(CommandRequest::Prompt {
        prompt: first_prompt,
        ..
    }) = unix::acp_command(&first)
    else {
        panic!("not a prompt")
    };
    assert!(
        !serde_json::to_string(&first_prompt)
            .unwrap()
            .contains("late hidden input")
    );
    relay
        .record_command_completed(
            "started-prompt",
            mj_core::relay::RelayCommandOutcome::Prompt {
                stop_reason: "end_turn".into(),
                usage: None,
                work_facts: None,
                diagnostic: None,
            },
        )
        .unwrap();
    drop(relay);
    let mut relay = DurableRelay::open(temp.path(), SESSION_ID, "1.0.0").unwrap();
    relay
        .record_observation(RelayObservation::SessionConfigured {
            config_options: vec![],
        })
        .unwrap();
    submit(&mut relay, "next-prompt", prompt("second"));
    let second = relay.claim_pending_commands(true).unwrap().remove(0);
    let Some(CommandRequest::Prompt { prompt, .. }) = unix::acp_command(&second) else {
        panic!("not a prompt")
    };
    assert_eq!(
        serde_json::to_string(&prompt)
            .unwrap()
            .matches("late hidden input")
            .count(),
        1
    );
}

// Hard-won: 0d930fcd3: checkpoint capture raced a delivery after its reply was lost.
#[tokio::test]
async fn checkpoint_snapshot_fence_waits_for_disconnected_delivery_apply() {
    use base64::Engine as _;
    use mj_core::project_memory::{
        ProjectMemorySnapshot, SwapOutcome, commit_canonical, read_canonical_state,
    };
    use mj_core::relay::{
        ProjectMemoryTransferAction as Action, ProjectMemoryTransferResult as Reply,
        ProjectMemoryUploadKind as Upload,
    };

    let temp = tempfile::tempdir().unwrap();
    let home = temp.path().join("home");
    let relay_root = temp.path().join("relay");
    let workspace = temp.path().join("workspace");
    std::fs::create_dir_all(workspace.join("app")).unwrap();
    let memory = ProjectMemoryLaunchConfig {
        project_key: "project".into(),
        root: home.join("projects/replica/memory"),
        baseline_root: home.join("projects/replica/.hel-memory-baseline"),
        repository_roots: BTreeMap::new(),
        mcp_delivery: ProjectMemoryMcpDelivery::Acp,
        history_socket: None,
    };
    let initial = ProjectMemorySnapshot {
        files: BTreeMap::from([("/note.md".into(), "old".into())]),
    };
    mj_core::project_memory::render_memory_tree(&memory.root, &initial, false).unwrap();
    mj_core::project_memory::render_memory_tree(&memory.baseline_root, &initial, false).unwrap();
    let canonical = temp.path().join("canonical/memory");
    let state = read_canonical_state(&canonical).unwrap();
    assert_eq!(
        commit_canonical(&canonical, &state, "other", &initial, None).unwrap(),
        SwapOutcome::Swapped
    );
    let (_, id, _) = super::project_memory::snapshot(&memory, None, &initial.version())
        .unwrap()
        .unwrap();
    let incoming = ProjectMemorySnapshot {
        files: BTreeMap::from([("/note.md".into(), "after apply".into())]),
    };
    let state = read_canonical_state(&canonical).unwrap();
    assert_eq!(
        commit_canonical(&canonical, &state, SESSION_ID, &incoming, Some(&id)).unwrap(),
        SwapOutcome::Swapped
    );
    let bytes = serde_json::to_vec(
        &mj_core::relay::ProjectMemoryWireTree::encode(incoming.clone(), RELAY_PROTOCOL_VERSION)
            .unwrap(),
    )
    .unwrap();

    let relay = Arc::new(RelayCell::new(
        DurableRelay::open(&relay_root, SESSION_ID, "test").unwrap(),
    ));
    let mut launch = launch_config(&home.to_string_lossy());
    launch.project_memory = Some(memory.clone());
    launch.write(&relay_root.join("launch.json")).unwrap();
    let capture = mj_checkpoint::checkpoint::CheckpointCaptureSpec {
        protocol_version: mj_checkpoint::checkpoint::CHECKPOINT_STAGING_PROTOCOL_VERSION,
        session: mj_core::archive::SessionManifest {
            id: SESSION_ID.into(),
            title: "test".into(),
            harness_kind: mj_core::config::HarnessKind::Codex,
            profile_id: "test".into(),
            native_session_id: "native-session".into(),
            created_at: "2026-11-27T00:00:00Z".into(),
            checkpointed_at: "2026-11-27T00:00:00Z".into(),
            hel_version: "test".into(),
            relay_version: "test".into(),
            adapter_version: "test".into(),
        },
        target: mj_core::archive::TargetManifest {
            template_id: "local".into(),
            target_kind: "local".into(),
            details: Default::default(),
        },
        bundle: mj_core::archive::BundleManifest {
            id: "bundle".into(),
            primary_repository: "app".into(),
        },
        relay_root: relay_root.clone(),
        harness_home: home,
        workspace_root: workspace,
        repositories: vec![mj_checkpoint::checkpoint::CheckpointRepositorySpec {
            id: "app".into(),
            relative_destination: "app".into(),
            capture: mj_checkpoint::checkpoint::CheckpointRepositoryCapture::PlainDirectory,
            origin_override: None,
        }],
        report_directories: Some(Vec::new()),
        allow_empty_native: true,
        stage_path: relay_root.join("checkpoint-stage"),
        refresh_existing: false,
    };
    let mut endpoint = unix::ProjectMemoryEndpoint::new(Some(memory.clone()));
    let (release, blocked) = std::sync::mpsc::channel();
    let block = Arc::new(unix::ProjectMemoryIoBlock {
        started: Default::default(),
        release: std::sync::Mutex::new(blocked),
        panic_after_release: false,
    });
    endpoint.io_block = Some(block.clone());
    let (client, server) = project_memory_socket(relay.clone(), endpoint.clone());
    let (reader, mut writer) = client.into_split();
    let mut lines = BufReader::new(reader).lines();
    let mut sequence = 0;
    release.send(Ok(())).unwrap();
    let begin = next_project_memory_transfer_exchange(
        &mut lines,
        &mut writer,
        &mut sequence,
        Action::BeginUpload {
            kind: Upload::Deliver {
                id: id.clone(),
                version: incoming.version(),
            },
            total_bytes: bytes.len() as u64,
        },
    )
    .await;
    block.started.notified().await;
    let transfer_id = match begin.body {
        RelayResponseBody::Ok {
            payload:
                RelayResponsePayload::ProjectMemoryTransfer {
                    result: Reply::UploadStarted { transfer_id },
                },
        } => transfer_id,
        body => panic!("unexpected begin: {body:?}"),
    };
    release.send(Ok(())).unwrap();
    let append = next_project_memory_transfer_exchange(
        &mut lines,
        &mut writer,
        &mut sequence,
        Action::AppendUpload {
            transfer_id,
            offset: 0,
            chunk: base64::engine::general_purpose::STANDARD.encode(&bytes),
        },
    )
    .await;
    block.started.notified().await;
    assert!(matches!(append.body, RelayResponseBody::Ok { .. }));
    let request = RelayRequestEnvelope {
        request_id: "lost-delivery".into(),
        protocol_version: RELAY_PROTOCOL_VERSION,
        request: RelayRequest::ProjectMemoryTransfer {
            action: Action::CommitUpload { transfer_id },
        },
    };
    let mut frame = serde_json::to_vec(&request).unwrap();
    frame.push(b'\n');
    writer.write_all(&frame).await.unwrap();
    block.started.notified().await;
    writer.shutdown().await.unwrap();
    drop(writer);
    drop(lines);
    endpoint.io_disconnected.notified().await;

    // The lost reply came from an earlier turn. This checkpoint's own sync
    // fails before Snapshot, so it must still fence that earlier delivery.
    let mut checkpoint_endpoint = endpoint.clone();
    checkpoint_endpoint.io_block = None;
    let (failed_client, failed_server) =
        project_memory_socket(relay.clone(), checkpoint_endpoint.clone());
    let (failed_reader, mut failed_writer) = failed_client.into_split();
    let mut failed_lines = BufReader::new(failed_reader).lines();
    let rejected = project_memory_transfer_exchange_at(
        &mut failed_lines,
        &mut failed_writer,
        "failed-checkpoint-sync",
        98,
        Action::BeginTurnSnapshot {
            absorbed: None,
            head_version: incoming.version(),
        },
    )
    .await;
    assert!(matches!(rejected.body, RelayResponseBody::Error { .. }));
    drop(failed_writer);
    drop(failed_lines);
    failed_server.await.unwrap().unwrap();

    let (fence_client, fence_server) = project_memory_socket(relay, checkpoint_endpoint);
    let (reader, mut writer) = fence_client.into_split();
    let mut lines = BufReader::new(reader).lines();
    let state = read_canonical_state(&canonical).unwrap();
    // Clear notifications from the earlier upload before observing the fence.
    endpoint.io_requested.notified().await;
    let (replica, record) = {
        let fence = async {
            let response = project_memory_transfer_exchange(
                &mut lines,
                &mut writer,
                "fence",
                Action::BeginTurnSnapshot {
                    absorbed: state.absorbed.get(SESSION_ID).cloned(),
                    head_version: state.version,
                },
            )
            .await;
            assert!(matches!(
                response.body,
                RelayResponseBody::Ok {
                    payload: RelayResponsePayload::ProjectMemoryTransfer {
                        result: Reply::SnapshotStarted { .. } | Reply::InSync
                    }
                }
            ));
            let stage = mj_core::runtime::spawn_blocking(move || {
                mj_checkpoint::checkpoint::capture_checkpoint(
                    &capture,
                    &mj_checkpoint::archive::SystemGit,
                )
            })
            .await
            .unwrap()
            .unwrap()
            .stage_path;
            let manifest: serde_json::Value =
                serde_json::from_slice(&std::fs::read(stage.join("stage.json")).unwrap()).unwrap();
            let artifacts = manifest["native_artifacts"].as_array().unwrap();
            let captured = |name: &str| {
                let artifact = artifacts
                    .iter()
                    .find(|artifact| artifact["relative_path"] == name)
                    .unwrap();
                std::fs::read(stage.join(artifact["body_path"].as_str().unwrap())).unwrap()
            };
            let replica = captured("projects/replica/memory/note.md");
            let record: serde_json::Value = serde_json::from_slice(&captured(
                "projects/replica/.hel-memory-baseline/.hel-memory-record.json",
            ))
            .unwrap();
            (replica, record)
        };
        tokio::pin!(fence);
        tokio::select! {
            () = endpoint.io_requested.notified() => {},
            result = &mut fence => panic!("fence completed before queueing: {result:?}"),
        }
        assert!(
            tokio::time::timeout(std::time::Duration::from_millis(100), &mut fence)
                .await
                .is_err(),
            "capture must wait for the admitted delivery"
        );
        release.send(Ok(())).unwrap();
        fence.await
    };
    assert_eq!(replica, b"after apply");
    assert_eq!(record["base"]["files"]["/note.md"], "after apply");
    assert!(record["incoming"].is_null());
    drop(writer);
    drop(lines);
    fence_server.await.unwrap().unwrap();
    server.await.unwrap().unwrap();
}

// Hard-won: 0d930fcd3: an ABA head could leave a late pull-only delivery valid after a fence.
#[tokio::test]
async fn checkpoint_snapshot_fence_makes_buffered_delivery_stale_after_aba() {
    use base64::Engine as _;
    use mj_core::project_memory::{
        ProjectMemorySnapshot, ProjectMemoryStore, SwapOutcome, commit_canonical,
        read_canonical_state,
    };
    use mj_core::relay::{
        ProjectMemoryDeliveryOutcome, ProjectMemoryTransferAction as Action,
        ProjectMemoryTransferResult as Reply, ProjectMemoryUploadKind as Upload,
    };

    let temp = tempfile::tempdir().unwrap();
    let memory = ProjectMemoryLaunchConfig {
        project_key: "project".into(),
        root: temp.path().join("replica"),
        baseline_root: temp.path().join("baseline"),
        repository_roots: BTreeMap::new(),
        mcp_delivery: ProjectMemoryMcpDelivery::Acp,
        history_socket: None,
    };
    let initial = ProjectMemorySnapshot {
        files: BTreeMap::from([("/note.md".into(), "initial".into())]),
    };
    mj_core::project_memory::render_memory_tree(&memory.root, &initial, false).unwrap();
    mj_core::project_memory::render_memory_tree(&memory.baseline_root, &initial, false).unwrap();
    let canonical = temp.path().join("canonical/memory");
    let state = read_canonical_state(&canonical).unwrap();
    assert_eq!(
        commit_canonical(&canonical, &state, "other", &initial, None).unwrap(),
        SwapOutcome::Swapped
    );
    let (_, first_id, _) = super::project_memory::snapshot(&memory, None, &initial.version())
        .unwrap()
        .unwrap();
    assert_eq!(
        super::project_memory::deliver(
            &memory,
            &first_id,
            initial.clone(),
            initial.version(),
            &Default::default()
        )
        .unwrap(),
        ProjectMemoryDeliveryOutcome::Delivered
    );
    let foreign = ProjectMemorySnapshot {
        files: BTreeMap::from([("/note.md".into(), "foreign".into())]),
    };
    let state = read_canonical_state(&canonical).unwrap();
    assert_eq!(
        commit_canonical(&canonical, &state, "other", &foreign, None).unwrap(),
        SwapOutcome::Swapped
    );
    let (base, id, replica) = super::project_memory::snapshot(&memory, None, &foreign.version())
        .unwrap()
        .unwrap();
    assert_eq!(base, replica);
    let state = read_canonical_state(&canonical).unwrap();
    assert_eq!(
        commit_canonical(&canonical, &state, SESSION_ID, &foreign, Some(&id)).unwrap(),
        SwapOutcome::Swapped
    );
    let state = read_canonical_state(&canonical).unwrap();
    assert_eq!(
        commit_canonical(&canonical, &state, "other", &initial, None).unwrap(),
        SwapOutcome::Swapped
    );
    let state = read_canonical_state(&canonical).unwrap();
    assert_eq!(state.version, initial.version());
    assert_eq!(state.absorbed.get(SESSION_ID), Some(&id));

    let relay = Arc::new(RelayCell::new(
        DurableRelay::open(temp.path().join("relay"), SESSION_ID, "test").unwrap(),
    ));
    let endpoint = unix::ProjectMemoryEndpoint::new(Some(memory.clone()));
    let (client, server) = project_memory_socket(relay.clone(), endpoint.clone());
    let (reader, mut writer) = client.into_split();
    let mut lines = BufReader::new(reader).lines();
    let mut sequence = 0;
    let bytes = serde_json::to_vec(
        &mj_core::relay::ProjectMemoryWireTree::encode(foreign.clone(), RELAY_PROTOCOL_VERSION)
            .unwrap(),
    )
    .unwrap();
    let begin = next_project_memory_transfer_exchange(
        &mut lines,
        &mut writer,
        &mut sequence,
        Action::BeginUpload {
            kind: Upload::Deliver {
                id: id.clone(),
                version: foreign.version(),
            },
            total_bytes: bytes.len() as u64,
        },
    )
    .await;
    let transfer_id = match begin.body {
        RelayResponseBody::Ok {
            payload:
                RelayResponsePayload::ProjectMemoryTransfer {
                    result: Reply::UploadStarted { transfer_id },
                },
        } => transfer_id,
        body => panic!("unexpected begin: {body:?}"),
    };
    let append = next_project_memory_transfer_exchange(
        &mut lines,
        &mut writer,
        &mut sequence,
        Action::AppendUpload {
            transfer_id,
            offset: 0,
            chunk: base64::engine::general_purpose::STANDARD.encode(&bytes),
        },
    )
    .await;
    assert!(matches!(append.body, RelayResponseBody::Ok { .. }));

    let (fence_client, fence_server) = project_memory_socket(relay, endpoint);
    let (fence_reader, mut fence_writer) = fence_client.into_split();
    let mut fence_lines = BufReader::new(fence_reader).lines();
    let fence = project_memory_transfer_exchange(
        &mut fence_lines,
        &mut fence_writer,
        "fence",
        Action::BeginTurnSnapshot {
            absorbed: state.absorbed.get(SESSION_ID).cloned(),
            head_version: state.version,
        },
    )
    .await;
    assert!(matches!(
        fence.body,
        RelayResponseBody::Ok {
            payload: RelayResponsePayload::ProjectMemoryTransfer {
                result: Reply::SnapshotStarted { .. }
            }
        }
    ));
    let late = next_project_memory_transfer_exchange(
        &mut lines,
        &mut writer,
        &mut sequence,
        Action::CommitUpload { transfer_id },
    )
    .await;
    assert!(matches!(
        late.body,
        RelayResponseBody::Ok {
            payload: RelayResponsePayload::ProjectMemoryTransfer {
                result: Reply::Delivered {
                    outcome: ProjectMemoryDeliveryOutcome::Stale
                }
            }
        }
    ));
    assert_eq!(
        ProjectMemoryStore::new(&memory.root).snapshot().unwrap(),
        initial
    );
    drop(writer);
    drop(lines);
    drop(fence_writer);
    drop(fence_lines);
    server.await.unwrap().unwrap();
    fence_server.await.unwrap().unwrap();
}

#[tokio::test]
async fn turn_memory_protocol_gates_old_peers_reports_busy_and_pages_delivery() {
    use base64::Engine as _;
    use mj_core::relay::{
        ProjectMemoryTransferAction as Action, ProjectMemoryTransferResult as ResultKind,
        ProjectMemoryUploadKind as UploadKind,
    };
    let directory = tempfile::tempdir().unwrap();
    let memory = ProjectMemoryLaunchConfig {
        history_socket: None,
        project_key: "project".into(),
        root: directory.path().join("replica"),
        baseline_root: directory.path().join("baseline"),
        repository_roots: BTreeMap::new(),
        mcp_delivery: ProjectMemoryMcpDelivery::Acp,
    };
    let tree = mj_core::project_memory::ProjectMemorySnapshot {
        files: BTreeMap::from([(
            "/large.md".into(),
            incompressible_memory_text(10 * 1024 * 1024),
        )]),
    };
    mj_core::project_memory::render_memory_tree(&memory.baseline_root, &tree, false).unwrap();
    mj_core::project_memory::render_memory_tree(&memory.root, &tree, false).unwrap();
    let relay = Arc::new(RelayCell::new(
        DurableRelay::open(directory.path().join("relay"), SESSION_ID, "test").unwrap(),
    ));
    let tools = relay.read(move |relay| relay.tools_in_flight()).await;
    let endpoint = unix::ProjectMemoryEndpoint::new(Some(memory.clone()));
    let (client, server) = project_memory_socket(relay, endpoint);
    let (reader, mut writer) = client.into_split();
    let mut lines = BufReader::new(reader).lines();
    let mut sequence = 0;
    let action = Action::BeginTurnSnapshot {
        absorbed: None,
        head_version: tree.version(),
    };
    let old =
        project_memory_transfer_exchange_at(&mut lines, &mut writer, "old", 98, action.clone())
            .await;
    assert!(matches!(old.body, RelayResponseBody::Error { .. }));
    let call: SessionUpdate = serde_json::from_value(serde_json::json!({"sessionUpdate":"tool_call", "toolCallId":"live", "title":"write", "kind":"execute", "status":"in_progress"})).unwrap();
    tools.observe_for_owner(&call, 1, mj_core::activity::ForegroundOwner::Unowned);
    let busy = next_project_memory_transfer_exchange(
        &mut lines,
        &mut writer,
        &mut sequence,
        action.clone(),
    )
    .await;
    assert!(matches!(
        busy.body,
        RelayResponseBody::Ok {
            payload: RelayResponsePayload::ProjectMemoryTransfer {
                result: ResultKind::Busy
            }
        }
    ));
    tools.retire_owner(&mj_core::activity::ForegroundOwner::Unowned);
    let response =
        next_project_memory_transfer_exchange(&mut lines, &mut writer, &mut sequence, action).await;
    let (transfer_id, total_bytes) = match response.body {
        RelayResponseBody::Ok {
            payload:
                RelayResponsePayload::ProjectMemoryTransfer {
                    result:
                        ResultKind::SnapshotStarted {
                            transfer_id,
                            total_bytes,
                        },
                },
        } => (transfer_id, total_bytes),
        other => panic!("unexpected snapshot: {other:?}"),
    };
    assert!(total_bytes > mj_core::relay::MAX_FRAME_BYTES as u64);
    let mut bytes = Vec::new();
    let mut offset = 0;
    loop {
        let response = next_project_memory_transfer_exchange(
            &mut lines,
            &mut writer,
            &mut sequence,
            Action::ReadSnapshotPage {
                transfer_id,
                offset,
            },
        )
        .await;
        let (next, complete, chunk) = match response.body {
            RelayResponseBody::Ok {
                payload:
                    RelayResponsePayload::ProjectMemoryTransfer {
                        result:
                            ResultKind::SnapshotPage {
                                next_offset,
                                complete,
                                chunk,
                                ..
                            },
                    },
            } => (next_offset, complete, chunk),
            other => panic!("unexpected page: {other:?}"),
        };
        bytes.extend(
            base64::engine::general_purpose::STANDARD
                .decode(chunk)
                .unwrap(),
        );
        offset = next;
        if complete {
            break;
        }
    }
    let snapshot: mj_core::relay::ProjectMemoryTurnSnapshot =
        serde_json::from_slice(&bytes).unwrap();
    assert_eq!(snapshot.tree.decode().unwrap(), tree);
    let upload = serde_json::to_vec(
        &mj_core::relay::ProjectMemoryWireTree::encode(tree.clone(), RELAY_PROTOCOL_VERSION)
            .unwrap(),
    )
    .unwrap();
    assert!(upload.len() > mj_core::relay::MAX_FRAME_BYTES);
    let result = upload_project_memory_bytes(
        &mut lines,
        &mut writer,
        &mut sequence,
        &upload,
        UploadKind::Deliver {
            id: snapshot.id,
            version: tree.version(),
        },
    )
    .await;
    assert!(matches!(
        result,
        RelayResponsePayload::ProjectMemoryTransfer {
            result: ResultKind::Delivered {
                outcome: mj_core::relay::ProjectMemoryDeliveryOutcome::Delivered
            }
        }
    ));
    let response = next_project_memory_transfer_exchange(
        &mut lines,
        &mut writer,
        &mut sequence,
        Action::BeginTurnSnapshot {
            absorbed: None,
            head_version: tree.version(),
        },
    )
    .await;
    assert!(matches!(
        response.body,
        RelayResponseBody::Ok {
            payload: RelayResponsePayload::ProjectMemoryTransfer {
                result: ResultKind::InSync
            }
        }
    ));
    drop(writer);
    drop(lines);
    server.await.unwrap().unwrap();
}

// Hard-won: 844612f9f: Busy was returned before the uploaded tree was decoded.
#[tokio::test]
async fn deliver_decodes_uploaded_tree_before_busy_check() {
    use base64::Engine as _;
    use mj_core::relay::{
        ProjectMemoryTransferAction as Action, ProjectMemoryTransferResult as ResultKind,
        ProjectMemoryUploadKind as UploadKind,
    };
    let directory = tempfile::tempdir().unwrap();
    let memory = ProjectMemoryLaunchConfig {
        history_socket: None,
        project_key: "project".into(),
        root: directory.path().join("replica"),
        baseline_root: directory.path().join("baseline"),
        repository_roots: BTreeMap::new(),
        mcp_delivery: ProjectMemoryMcpDelivery::Acp,
    };
    std::fs::create_dir_all(&memory.root).unwrap();
    std::fs::create_dir_all(&memory.baseline_root).unwrap();
    let relay = Arc::new(RelayCell::new(
        DurableRelay::open(directory.path().join("relay"), SESSION_ID, "test").unwrap(),
    ));
    let tools = relay.read(move |relay| relay.tools_in_flight()).await;
    let call: SessionUpdate = serde_json::from_value(serde_json::json!({"sessionUpdate":"tool_call", "toolCallId":"live", "title":"write", "kind":"execute", "status":"in_progress"})).unwrap();
    tools.observe_for_owner(&call, 1, mj_core::activity::ForegroundOwner::Unowned);
    let endpoint = unix::ProjectMemoryEndpoint::new(Some(memory));
    let (client, server) = project_memory_socket(relay, endpoint);
    let (reader, mut writer) = client.into_split();
    let mut lines = BufReader::new(reader).lines();
    let mut sequence = 0;
    let bytes = serde_json::to_vec(&mj_core::relay::ProjectMemoryWireTree::Gzip {
        gzip: "invalid base64".into(),
    })
    .unwrap();
    let response = next_project_memory_transfer_exchange(
        &mut lines,
        &mut writer,
        &mut sequence,
        Action::BeginUpload {
            kind: UploadKind::Deliver {
                id: "unused".into(),
                version: mj_core::project_memory::ProjectMemorySnapshot::default().version(),
            },
            total_bytes: bytes.len() as u64,
        },
    )
    .await;
    let transfer_id = match response.body {
        RelayResponseBody::Ok {
            payload:
                RelayResponsePayload::ProjectMemoryTransfer {
                    result: ResultKind::UploadStarted { transfer_id },
                },
        } => transfer_id,
        other => panic!("unexpected upload response: {other:?}"),
    };
    let response = next_project_memory_transfer_exchange(
        &mut lines,
        &mut writer,
        &mut sequence,
        Action::AppendUpload {
            transfer_id,
            offset: 0,
            chunk: base64::engine::general_purpose::STANDARD.encode(&bytes),
        },
    )
    .await;
    assert!(matches!(response.body, RelayResponseBody::Ok { .. }));
    let response = next_project_memory_transfer_exchange(
        &mut lines,
        &mut writer,
        &mut sequence,
        Action::CommitUpload { transfer_id },
    )
    .await;
    assert!(matches!(response.body, RelayResponseBody::Error { .. }));
    drop(writer);
    drop(lines);
    server.await.unwrap().unwrap();
}

#[tokio::test]
async fn submit_peer_mailbox_socket_acceptance_wakes_dispatch() {
    let temp = tempfile::tempdir().unwrap();
    let relay = Arc::new(RelayCell::new(
        DurableRelay::open(temp.path(), SESSION_ID, "test").unwrap(),
    ));
    let (wake_tx, mut wake_rx) = mpsc::channel(1);
    let (server, client) = tokio::net::UnixStream::pair().unwrap();
    let server_task = mj_core::runtime::spawn(unix::serve_client(
        server,
        relay,
        wake_tx,
        test_credentials(),
        None,
        fatal_reports().0,
    ));
    let (reader, mut writer) = client.into_split();
    let mut lines = BufReader::new(reader).lines();
    let event = mj_core::mailbox::MailboxEvent {
        key: "socket-peer".into(),
        source: "parent".into(),
        wake: true,
        created_at_ms: 1,
        body: mj_core::mailbox::MailboxEventBody::ParentMessage {
            text: "hello".into(),
        },
    };
    let payload = delegation_exchange(
        &mut lines,
        &mut writer,
        RelayRequest::SubmitPeerMailbox {
            command_id: mj_core::mailbox::mailbox_command_id(&event.key),
            event,
            after_event_keys: vec![],
        },
    )
    .await;
    assert!(matches!(
        payload,
        RelayResponsePayload::PeerMailboxAccepted { .. }
    ));
    assert!(
        tokio::time::timeout(crate::test_support::IO_TIMEOUT, wake_rx.recv())
            .await
            .unwrap()
            .is_some()
    );
    drop(writer);
    server_task.await.unwrap().unwrap();
}

// Hard-won: 538c97179: reading quiescence through the relay writer stalled an
// empty hook drain behind a sync write.
#[tokio::test(flavor = "current_thread")]
async fn injected_sync_stall_does_not_block_empty_claude_or_codex_hook() {
    use crate::relay::HarnessTurnPolicy;
    for (policy, hook) in [
        (HarnessTurnPolicy::ClaudeAdapter, "PostToolBatch"),
        (HarnessTurnPolicy::CodexAdapter, "PostToolUse"),
    ] {
        let temp = tempfile::tempdir().unwrap();
        let mut durable = DurableRelay::open(temp.path(), SESSION_ID, "test").unwrap();
        durable.set_harness_turn_policy(policy);
        durable.set_mailbox_delivery_mode(mj_core::mailbox::MailboxDeliveryMode::ToolBoundary);
        let relay = Arc::new(RelayCell::new(durable));
        let (server, client) = tokio::net::UnixStream::pair().unwrap();
        let (wake, _rx) = mpsc::channel(1);
        let task = mj_core::runtime::spawn(unix::serve_client_with_memory(
            server,
            relay.clone(),
            wake,
            test_credentials(),
            unix::ConnectionRuntime::default(),
            fatal_reports().0,
        ));
        let (held_tx, held_rx) = tokio::sync::oneshot::channel();
        let (release_tx, release_rx) = std::sync::mpsc::channel();
        let relay_for_holder = relay.clone();
        let holder = mj_core::runtime::spawn(async move {
            relay_for_holder
                .write(move |_| {
                    held_tx.send(()).unwrap();
                    release_rx.recv().unwrap();
                })
                .await;
        });
        held_rx.await.unwrap();
        let (reader, mut writer) = client.into_split();
        let mut lines = BufReader::new(reader).lines();
        let payload = delegation_exchange(
            &mut lines,
            &mut writer,
            RelayRequest::DrainMailbox {
                hook_event: hook.into(),
                conversation_id: None,
                initial_num_steps: None,
            },
        )
        .await;
        assert!(matches!(
            payload,
            RelayResponsePayload::MailboxDrained {
                lease_id: None,
                count: 0,
                ..
            }
        ));
        drop(writer);
        drop(lines);
        release_tx.send(()).unwrap();
        holder.await.unwrap();
        task.await.unwrap().unwrap();
    }
}

#[tokio::test]
async fn coalescing_deadline_flushes_without_another_event() {
    let temp = tempfile::tempdir().unwrap();
    let relay = Arc::new(RelayCell::new(
        DurableRelay::open(temp.path(), SESSION_ID, "test").unwrap(),
    ));
    let (event_tx, event_rx) = runtime_event_channel();
    let (wake_tx, wake_rx) = mpsc::channel(1);
    let (command_tx, _command_rx) = mpsc::channel(4);
    let coordinator = mj_core::runtime::spawn(run_relay_coordinator(
        relay.clone(),
        event_rx,
        wake_rx,
        command_tx,
    ));
    event_tx
        .send(RuntimeEvent::SessionUpdate {
            update: serde_json::to_value(SessionUpdate::AgentMessageChunk(ContentChunk::new(
                ContentBlock::from("timer"),
            )))
            .unwrap(),
        })
        .unwrap();
    wait_until_async(
        || async {
            relay
                .read(|relay| {
                    relay
                        .events_after(0, RELAY_EVENT_GENESIS_DIGEST)
                        .unwrap()
                        .iter()
                        .any(|event| matches!(&event.observation, RelayObservation::SessionUpdate { update } if matches!(update.as_ref(), SessionUpdate::AgentMessageChunk(_))))
                })
                .await
        },
        "coalesced chunk did not flush on its timer",
    )
    .await;
    drop(event_tx);
    drop(wake_tx);
    coordinator.await.unwrap().unwrap();
}

#[tokio::test]
async fn live_ckpt_seed_running_prompt_restart() {
    use agent_client_protocol::v1::schema::ToolCall;
    use mj_core::archive::{CanonicalExecutionState, CanonicalTranscriptBody};
    use mj_core::relay::{RELAY_EVENT_FORMAT_V2, RelayEvent, relay_event_digest};
    use mj_core::state::{MaterializedExecutionState, MaterializedSession, TranscriptBody};
    use mj_transcript::projection::{
        apply_committed_projection_event, canonical_session_from_materialized, project_relay_event,
    };

    let mut projection = MaterializedSession::empty(SESSION_ID);
    let apply = |projection: &mut MaterializedSession, observation| {
        let mut event = RelayEvent {
            format: RELAY_EVENT_FORMAT_V2,
            ordinal: projection.applied_event_ordinal + 1,
            previous_digest: String::new(),
            digest: String::new(),
            recorded_at_ms: 100,
            command_id: None,
            observation,
        };
        event.digest = relay_event_digest(&event).unwrap();
        let mutation = project_relay_event(projection, &event).unwrap().mutation;
        apply_committed_projection_event(projection, &event, mutation).unwrap();
    };
    apply(
        &mut projection,
        RelayObservation::CommandQueued {
            command_id: "prompt-one".into(),
            command: RelayCommand::Prompt {
                prompt: vec![ContentBlock::from("work")],
            },
            created_at_ms: 100,
            insert_at_front: false,
        },
    );
    apply(
        &mut projection,
        RelayObservation::CommandStarted {
            command_id: "prompt-one".into(),
            started_at_ms: 100,
        },
    );
    apply(
        &mut projection,
        RelayObservation::SessionUpdate {
            update: Box::new(SessionUpdate::ToolCall(ToolCall::new("tool-one", "work"))),
        },
    );
    apply(
        &mut projection,
        RelayObservation::SessionUpdate {
            update: Box::new(SessionUpdate::AgentMessageChunk(ContentChunk::new(
                ContentBlock::from("unfinished"),
            ))),
        },
    );
    let mut canonical = canonical_session_from_materialized(&projection).unwrap();
    assert!(matches!(
        canonical.session.execution,
        CanonicalExecutionState::Running { .. }
    ));
    assert!(canonical.transcript.iter().any(|item| matches!(
        item.body,
        CanonicalTranscriptBody::Agent {
            streaming: true,
            ..
        }
    )));
    assert!(
        canonical
            .validate()
            .unwrap_err()
            .to_string()
            .contains("not idle")
    );
    let mut probe = canonical.clone();
    probe.session.execution = CanonicalExecutionState::Idle;
    assert!(
        probe
            .validate()
            .unwrap_err()
            .to_string()
            .contains("still streaming")
    );
    // A stale S=1 unused marker is unsafe at F=4 after a prompt started.
    // The real seed builder accepts the projection without archive validation.
    canonical.native_use_evidence = Some(mj_core::relay::NativeSessionUseEvidence {
        version: 1,
        native_session_id: "native".into(),
        opened_ordinal: Some(1),
        usage: mj_core::relay::NativeSessionUse::Unused,
    });
    let seed = mj_checkpoint::checkpoint::relay_seed_for_restore(
        &canonical,
        true,
        mj_checkpoint::checkpoint::QueueRestorePolicy::Restore,
    )
    .unwrap();
    assert_eq!(
        seed.native_use_evidence.as_ref().unwrap().usage,
        mj_core::relay::NativeSessionUse::Unused
    );
    let frontier = seed.event_frontier;
    let digest = seed.event_frontier_digest.clone();
    let temp = tempfile::tempdir().unwrap();
    let root = temp.path().to_owned();
    std::fs::write(
        mj_core::relay::restored_relay_seed_path(&root),
        serde_json::to_vec(&seed).unwrap(),
    )
    .unwrap();
    let mut config = launch_config(temp.path().join("profile").to_str().unwrap());
    config.cwd = root.clone();
    expect_daemon_launch_failure(&root, config).await;
    let mut relay = DurableRelay::open(&root, SESSION_ID, "1.0.0").unwrap();
    let response = relay.handle(RelayRequestEnvelope {
        request_id: "attach-seed".into(),
        protocol_version: RELAY_PROTOCOL_VERSION,
        request: RelayRequest::Attach {
            after_ordinal: frontier,
            after_digest: digest,
            known_state_digest: None,
        },
    });
    let RelayResponseBody::Ok {
        payload: RelayResponsePayload::Attached { events, .. },
    } = response.body
    else {
        panic!("attach failed: {:?}", response.body)
    };
    assert_eq!(
        events
            .iter()
            .filter(|event| matches!(event.observation, RelayObservation::SessionRestarted))
            .count(),
        1
    );
    for event in events {
        let mutation = project_relay_event(&projection, &event).unwrap().mutation;
        apply_committed_projection_event(&mut projection, &event, mutation).unwrap();
    }
    let tool = projection
        .transcript
        .iter()
        .find(|item| item.stable_id == "tool:tool-one")
        .unwrap();
    let TranscriptBody::Tool { call, .. } = &tool.body else {
        panic!("missing tool")
    };
    assert_eq!(
        call.typed_status(),
        agent_client_protocol::v1::schema::ToolCallStatus::Pending
    );
    // A user prompt has an active turn, so restart alone does not settle it.
    assert!(matches!(
        projection.execution,
        MaterializedExecutionState::Running { .. }
    ));
    assert!(projection.transcript.iter().any(|item| matches!(
        item.body,
        TranscriptBody::Agent {
            streaming: true,
            ..
        }
    )));
}
