//! A client that launches the daemon must explain why the daemon failed, not
//! that the endpoint the daemon never published is missing.
//!
//! The incident: an auto-upgraded release `mj` launched its daemon against a
//! store already migrated by a newer build. The daemon exited at once with the
//! schema error in `daemon.log`, while the client dialed the absent
//! `daemon.json` for its whole startup budget and then blamed that file.

mod common;

use std::{fs, process::Command};

fn upgrade_storage() -> common::DaemonStorage {
    let root = tempfile::tempdir().unwrap();
    let data = root.path().join("data");
    let config = root.path().join("config");
    fs::create_dir_all(&config).unwrap();
    fs::write(
        config.join("config.toml"),
        "version = 1\n[phone]\nenabled = false\n",
    )
    .unwrap();
    common::DaemonStorage::new(root, config, data)
}

/// Ask a daemon to prepare for replacement, as a client does. A daemon with
/// its own work in flight answers `UpgradePending` and starts draining, so a
/// client asks again until the daemon has closed admission. Panics, naming
/// what the daemon was waiting for, when that does not happen.
// Its callers are the login terminal tests, which need a Unix PTY.
#[cfg(unix)]
async fn prepare_upgrade(metadata: &mj_client::daemon::DaemonMetadata) {
    use mj_client::daemon::{DaemonAction, DaemonClient, DaemonReply};
    let request = |action| async {
        DaemonClient::connect(metadata.clone())
            .await
            .unwrap()
            .request(action)
            .await
            .unwrap()
    };
    let deadline = std::time::Instant::now() + std::time::Duration::from_secs(20);
    loop {
        match request(DaemonAction::PrepareUpgrade).await {
            DaemonReply::Done => return,
            DaemonReply::UpgradePending if std::time::Instant::now() < deadline => {
                let blockers = request(DaemonAction::UpgradeBlockers).await;
                eprintln!("upgrade preparation is waiting for {blockers:?}");
                tokio::time::sleep(std::time::Duration::from_millis(50)).await;
            }
            reply => panic!(
                "upgrade preparation was not admitted: {reply:?}; the daemon reports {:?}",
                request(DaemonAction::UpgradeBlockers).await
            ),
        }
    }
}

fn upgrade_command(storage: &common::DaemonStorage) -> Command {
    let mut command = Command::new(env!("CARGO_BIN_EXE_mj"));
    common::own_test_daemons(&mut command)
        .args(["--instance", "upgrade-test"])
        .env("MJ_DATA_DIR", storage.path().join("data"))
        .env("MJ_CONFIG_DIR", storage.path().join("config"))
        .env("MJOLNIR_NO_UPDATE_CHECK", "1");
    command
}

fn ordinary_startup_command(storage: &common::DaemonStorage) -> Command {
    let mut command = upgrade_command(storage);
    command.args(["daemon", "endpoint", "--json"]);
    command
}

// Hard-won: a06334f2e2: redirected bare mj started the daemon and consumed first-launch placement.
#[test]
fn redirected_bare_mj_leaves_first_launch_placement_unset() {
    let root = tempfile::tempdir().unwrap();
    let config = root.path().join("config");
    let data = root.path().join("data");
    fs::create_dir(&config).unwrap();
    fs::create_dir(&data).unwrap();
    let _storage = common::DaemonStorage::new(root, config.clone(), data.clone());
    let output = mj_core::subprocess::run_with_input(
        common::own_test_daemons(&mut Command::new(env!("CARGO_BIN_EXE_mj")))
            .args(["--instance", "redirected-bare-mj"])
            .env("MJ_CONFIG_DIR", &config)
            .env("MJ_DATA_DIR", &data)
            .env("MJOLNIR_NO_UPDATE_CHECK", "1"),
        &[],
    )
    .unwrap();
    assert!(
        output.status.success(),
        "{}: {}",
        output.status,
        String::from_utf8_lossy(&output.stderr)
    );
    assert_eq!(
        String::from_utf8(output.stdout)
            .unwrap()
            .lines()
            .collect::<Vec<_>>(),
        [
            "Welcome to Mjolnir",
            "Run `mj doctor` for non-interactive validation."
        ]
    );
    assert!(!data.join("daemon.json").exists());
    assert!(!data.join("mj.sqlite3").exists());
}

/// A configured Apple runtime is started by the real daemon startup path.
/// The fake CLI holds its start operation until this test observes a
/// successful management request, proving that the daemon does not wait for
/// the external service before it begins serving.
#[cfg(target_os = "macos")]
#[test]
fn daemon_starts_a_stopped_apple_container_runtime_without_delaying_serving() {
    use std::time::{Duration, Instant};

    let storage = upgrade_storage();
    let data = storage.path().join("data");
    let config = storage.path().join("config");
    fs::create_dir_all(&data).unwrap();
    let tools = storage.path().join("bin");
    fs::create_dir(&tools).unwrap();
    let log = storage.path().join("container-calls.log");
    let started = storage.path().join("container-started");
    let ready = storage.path().join("container-ready");
    let release = storage.path().join("container-release");
    mj_core::test_hooks::install_fake_command(
        &tools,
        "container",
        r#"printf '%s\n' "$*" >> "$MJ_TEST_CONTAINER_LOG"
if [ "$*" = "system status --format json" ]; then
  if [ -f "$MJ_TEST_CONTAINER_READY" ]; then
    printf '%s\n' '{"status":"running"}'
    exit 0
  fi
  printf '%s\n' '{"status":"unregistered"}'
  exit 1
fi
if [ "$1 $2" = "system start" ] && [ "$3" = "--enable-kernel-install" ]; then
  : > "$MJ_TEST_CONTAINER_STARTED"
  while [ ! -f "$MJ_TEST_CONTAINER_RELEASE" ]; do
    /bin/sleep 0.05
  done
  : > "$MJ_TEST_CONTAINER_READY"
  exit 0
fi
exit 64
"#,
    );
    let path = format!("{}:/usr/bin:/bin:/usr/sbin:/sbin", tools.display());
    let mut daemon_command = Command::new(env!("CARGO_BIN_EXE_mj"));
    common::own_test_daemons(&mut daemon_command)
        .arg("daemon-run")
        .env("MJ_DATA_DIR", &data)
        .env("MJ_CONFIG_DIR", &config)
        .env("PATH", path)
        .env("MJ_TEST_CONTAINER_LOG", &log)
        .env("MJ_TEST_CONTAINER_STARTED", &started)
        .env("MJ_TEST_CONTAINER_READY", &ready)
        .env("MJ_TEST_CONTAINER_RELEASE", &release)
        .env("MJOLNIR_NO_UPDATE_CHECK", "1")
        .stdin(std::process::Stdio::null())
        .stdout(std::process::Stdio::null())
        .stderr(std::process::Stdio::null());
    let mut daemon = daemon_command.spawn().unwrap();

    let deadline = Instant::now() + Duration::from_secs(30);
    while !started.exists() {
        assert!(
            daemon.try_wait().unwrap().is_none(),
            "the daemon exited before starting Apple container"
        );
        assert!(
            Instant::now() < deadline,
            "the daemon never asked to start Apple container"
        );
        std::thread::sleep(Duration::from_millis(25));
    }

    // The fake start remains blocked. A management response therefore proves
    // the real daemon startup task ran beside, not inside, its serving path.
    loop {
        let mut status = Command::new(env!("CARGO_BIN_EXE_mj"));
        let output = common::own_test_daemons(&mut status)
            .args(["daemon", "status"])
            .env("MJ_DATA_DIR", &data)
            .env("MJ_CONFIG_DIR", &config)
            .env("MJOLNIR_NO_UPDATE_CHECK", "1")
            .stdin(std::process::Stdio::null())
            .output()
            .unwrap();
        if output.status.success() && String::from_utf8_lossy(&output.stdout).contains(" started ")
        {
            break;
        }
        assert!(
            daemon.try_wait().unwrap().is_none(),
            "the daemon exited before it began serving"
        );
        assert!(
            Instant::now() < deadline,
            "the daemon never began serving while Apple container started"
        );
        std::thread::sleep(Duration::from_millis(25));
    }
    assert!(
        !ready.exists(),
        "the fake container service completed before the serving check"
    );

    fs::write(&release, b"").unwrap();
    while !ready.exists() {
        assert!(
            daemon.try_wait().unwrap().is_none(),
            "the daemon exited while starting Apple container"
        );
        assert!(
            Instant::now() < deadline,
            "the daemon never completed Apple container startup"
        );
        std::thread::sleep(Duration::from_millis(25));
    }
    // `start` creates `ready` before it exits. The status probe that verifies
    // the started service is a third CLI invocation after that, so wait for it
    // rather than reading concurrently with the daemon's next step.
    loop {
        let calls = fs::read_to_string(&log).unwrap_or_default();
        if calls.lines().count() >= 3 {
            break;
        }
        assert!(
            daemon.try_wait().unwrap().is_none(),
            "the daemon exited before verifying Apple container"
        );
        assert!(
            Instant::now() < deadline,
            "the daemon never verified Apple container after starting it"
        );
        std::thread::sleep(Duration::from_millis(25));
    }
    let calls = fs::read_to_string(&log).unwrap();
    assert!(
        calls.starts_with("system status --format json\nsystem start --enable-kernel-install\nsystem status --format json\n"),
        "unexpected container CLI sequence:\n{calls}"
    );

    let stopped = common::own_test_daemons(&mut Command::new(env!("CARGO_BIN_EXE_mj")))
        .args(["daemon", "stop"])
        .env("MJ_DATA_DIR", &data)
        .env("MJ_CONFIG_DIR", &config)
        .env("MJOLNIR_NO_UPDATE_CHECK", "1")
        .stdin(std::process::Stdio::null())
        .output()
        .unwrap();
    assert!(
        stopped.status.success(),
        "daemon stop failed: {}",
        String::from_utf8_lossy(&stopped.stderr)
    );
    let exit_deadline = Instant::now() + Duration::from_secs(30);
    let status = loop {
        if let Some(status) = daemon.try_wait().unwrap() {
            break status;
        }
        if Instant::now() >= exit_deadline {
            let _ = daemon.kill();
            let _ = daemon.wait();
            panic!("the daemon did not exit after daemon stop");
        }
        std::thread::sleep(Duration::from_millis(25));
    };
    assert!(status.success(), "daemon exited with {status}");
    drop(storage);
}

/// Run one concurrent upgrade client with its output in a file and a deadline.
///
/// A client whose output pipe a detached daemon inherited never reaches EOF,
/// so waiting on pipes could outlast the whole CI job. Files and a bounded
/// wait turn any such hang into a prompt failure that shows what the client
/// printed.
fn run_client_with_deadline(
    command: &mut Command,
    log: &std::path::Path,
) -> (std::process::ExitStatus, String) {
    use std::time::{Duration, Instant};
    let file = fs::File::create(log).unwrap();
    let mut child = command
        .stdin(std::process::Stdio::null())
        .stdout(file.try_clone().unwrap())
        .stderr(file)
        .spawn()
        .unwrap();
    let deadline = Instant::now() + Duration::from_secs(180);
    loop {
        if let Some(status) = child.try_wait().unwrap() {
            return (status, fs::read_to_string(log).unwrap_or_default());
        }
        if Instant::now() >= deadline {
            let _ = child.kill();
            let _ = child.wait();
            panic!(
                "upgrade client did not exit within 180s: {}",
                fs::read_to_string(log).unwrap_or_default()
            );
        }
        std::thread::sleep(Duration::from_millis(50));
    }
}

fn old_store(storage: &common::DaemonStorage) -> std::path::PathBuf {
    let path = current_store(storage);
    let connection = rusqlite::Connection::open(&path).unwrap();
    // 2.15.0's actual shape, not only a changed PRAGMA: migration 44 must
    // create the missing cache and advance the compatibility floor.
    // Hard-won: 803c9fe1: rewound upgrade fixtures retained the later mailbox failure column.
    // Hard-won: #1302: the old-store fixture must also remove the notification epoch.
    // Hard-won: 5f5e74082: kept current GitHub watch tables, so migration 85 found no v84 columns to drop.
    // Hard-won: a58ad7eb8: kept migration 116's prompt_history triggers, which name sessions, so migration 68's table rebuild failed.
    // Restore the singleton preference table used before schema 101.
    // Restore the review table before migrations 104 and 106 add these columns.
    // Restore prompt_history before migration 116 adds its triggers, search table and command column.
    // Hard-won: #1187: revision-121 cleanup triggers referenced tables removed by this legacy fixture.
    // Hard-won: 128c9a3de: revision-126 fixtures omitted historical harness constraints.
    connection
        .execute_batch(
            "ALTER TABLE session_targets DROP COLUMN data_root;
         DROP INDEX materialized_transcript_update_ordinal;
         DROP INDEX materialized_transcript_unsettled;
         ALTER TABLE materialized_transcript_items DROP COLUMN detail_offset;
         ALTER TABLE materialized_transcript_items DROP COLUMN detail_len;
         ALTER TABLE materialized_transcript_items DROP COLUMN item_kind;
         ALTER TABLE materialized_transcript_items DROP COLUMN settled;
         ALTER TABLE materialized_transcript_items DROP COLUMN update_ordinal;
         DROP INDEX IF EXISTS session_moves_source_environment;
         DROP INDEX IF EXISTS retained_move_sources_environment;
         ALTER TABLE session_moves DROP COLUMN source_environment_id;
         ALTER TABLE retained_move_sources DROP COLUMN environment_id;
         DROP TRIGGER IF EXISTS environment_report_registered;
         DROP TRIGGER IF EXISTS environment_report_updated;
         DROP TRIGGER IF EXISTS reclaimed_environment_owner_deleted;
         DROP TRIGGER IF EXISTS reclaimed_environment_binding_deleted;
         DROP TABLE IF EXISTS environment_reports;
         DROP TABLE IF EXISTS environment_bindings;
         DROP TABLE IF EXISTS environment_workers;
         DROP TABLE IF EXISTS environments;
         DROP TRIGGER IF EXISTS session_rows_deleted;
         DROP TRIGGER IF EXISTS session_rows_destroyed;
         DROP TRIGGER IF EXISTS mailbox_outbox_live_target;
         DROP TRIGGER IF EXISTS github_watch_subscriptions_live_session;
         DROP TRIGGER IF EXISTS github_watch_self_actions_live_session;
         DROP TRIGGER IF EXISTS github_watch_items_live_creator;
         DROP TRIGGER IF EXISTS github_watch_classifications_live_session;
         DROP TRIGGER IF EXISTS github_watch_classification_failures_live_session;
         DROP TRIGGER prompt_history_top_level_only;
         DROP TRIGGER prompt_history_child_registered;
         DROP TRIGGER prompt_history_session_destroyed;
         DROP TRIGGER prompt_history_text_insert;
         DROP TRIGGER prompt_history_text_delete;
         DROP TRIGGER prompt_history_text_update;
         DROP TABLE prompt_history_text;
         DROP INDEX prompt_history_command;
         ALTER TABLE sessions DROP COLUMN no_github_credentials;
         ALTER TABLE prompt_history DROP COLUMN command_id;
         ALTER TABLE turn_review_state ADD COLUMN active TEXT;
         ALTER TABLE turn_review_state DROP COLUMN open_reviews;
         ALTER TABLE turn_review_state DROP COLUMN push_findings;
         ALTER TABLE turn_review_state DROP COLUMN pending_followup;
         ALTER TABLE turn_review_state DROP COLUMN forward_attempts;
         ALTER TABLE turn_review_state DROP COLUMN declined_findings;
         ALTER TABLE subagent_sessions DROP COLUMN notification_epoch;
         ALTER TABLE mailbox_outbox DROP COLUMN failure;
         DROP TABLE quota_reset_cache;
         DROP TRIGGER subagent_accounting_kind_insert;
         DROP TRIGGER subagent_accounting_kind_update;
         DROP TABLE subagent_accounting;
         DROP TABLE session_turn_selections;
         DROP TABLE IF EXISTS github_watch_subscriptions;
         DROP TABLE IF EXISTS github_watch_self_actions;
         DROP TABLE IF EXISTS github_watch_tool_cursors;
         DROP TABLE IF EXISTS github_watch_classification_failures;
         DROP TABLE github_seen_items;
         DROP TABLE github_watch_items;
         DROP TABLE IF EXISTS github_watch_classifications;
         DROP TABLE github_watch_cursors;
         DROP TABLE IF EXISTS github_query_subscriptions;
         DROP TABLE IF EXISTS github_query_requests;
         DROP TABLE IF EXISTS github_query_cancellations;
         ALTER TABLE subagent_preference RENAME TO subagent_preference_profiled;
         CREATE TABLE subagent_preference (singleton INTEGER PRIMARY KEY CHECK(singleton = 1), policy TEXT NOT NULL CHECK(json_valid(policy)));
         INSERT INTO subagent_preference(singleton, policy)
             SELECT 1, policy FROM subagent_preference_profiled WHERE profile_id='';
         DROP TABLE subagent_preference_profiled;
         PRAGMA writable_schema=ON;
         UPDATE sqlite_schema SET sql=replace(sql, '''startup-cleanup'',', '')
             WHERE type='table' AND name='sessions';
         UPDATE sqlite_schema SET sql=replace(sql, 'harness_kind TEXT NOT NULL',
             'harness_kind TEXT NOT NULL CHECK(harness_kind IN (''codex'',''claude'',''kimi'',''grok'',''deepseek'',''muse'',''zcode''))')
             WHERE type='table' AND name IN ('sessions','hidden_native_sessions');
         PRAGMA writable_schema=RESET;
         ALTER TABLE sessions ADD COLUMN container_cpus TEXT;
         ALTER TABLE sessions ADD COLUMN container_memory TEXT;
         ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json;
         ALTER TABLE sessions DROP COLUMN close_kind;
         DELETE FROM schema_migrations WHERE version > 43;
         UPDATE schema_compatibility SET minimum_compatible_version = 43;
         PRAGMA user_version = 43;",
        )
        .unwrap();
    path
}

/// The `build_version` a daemon of this release publishes when it was built
/// from `revision`, committed `commit_offset` seconds after this build's
/// commit. `None` publishes no commit time.
fn same_release_build(revision: char, commit_offset: Option<i64>) -> String {
    let mut published = format!(
        "{}+{}",
        env!("CARGO_PKG_VERSION"),
        revision.to_string().repeat(40)
    );
    if let Some(offset) = commit_offset {
        let commit: i64 = mj_build_id::BUILD_COMMIT_TIME
            .parse()
            .expect("this test build knows its commit time");
        published.push_str(&format!(".c{}", commit + offset));
    }
    published
}

/// The version and short revision a startup notice names, without the commit
/// and build times. Take it from the production formatter so a version of a
/// different length, or a different revision abbreviation, still matches.
fn described_build(published: &str) -> String {
    mj_client::build_identity::BuildIdentity::parse(published)
        .expect("this test's build identities parse")
        .describe()
        .split(", ")
        .next()
        .expect("a described build starts with its version")
        .to_owned()
}

fn current_store(storage: &common::DaemonStorage) -> std::path::PathBuf {
    let path = storage.path().join("data/mj.sqlite3");
    mj_controller::database::save_state_to(&path, &Default::default()).unwrap();
    mj_controller::database::create_workspace_at(&path, "Keep my workspace").unwrap();
    path
}

struct OldDaemon(std::process::Child);

impl Drop for OldDaemon {
    fn drop(&mut self) {
        if !matches!(self.0.try_wait(), Ok(Some(_))) {
            if let Err(error) = self.0.kill() {
                eprintln!("stop old fixture daemon: {error}");
            }
            if let Err(error) = self.0.wait() {
                eprintln!("reap old fixture daemon: {error}");
            }
        }
    }
}

fn assert_upgraded(path: &std::path::Path) {
    let connection = rusqlite::Connection::open(path).unwrap();
    let revision: i64 = connection
        .query_row("PRAGMA user_version", [], |row| row.get(0))
        .unwrap();
    assert!(revision >= 44);
    assert_eq!(
        connection
            .query_row("SELECT count(*) FROM quota_reset_cache", [], |row| row
                .get::<_, i64>(0))
            .unwrap(),
        0
    );
    assert_eq!(
        connection
            .query_row(
                "SELECT count(*) FROM workspaces WHERE name = 'Keep my workspace'",
                [],
                |row| row.get::<_, i64>(0)
            )
            .unwrap(),
        1
    );
}

/// In `ps` the daemon was listed as `/proc/self/exe daemon-run`, so a person
/// could not find it by the name `mj` (launch finding R13-9). It is started
/// through `/proc/self/exe` so that it runs the client's own inode, and now
/// carries `mj` as its program name.
#[cfg(target_os = "linux")]
// Hard-won: 3374ef7ddf: Launch finding R13-9 found `/proc/self/exe daemon-run` made the daemon impossible to find as `mj`; the test checks its published process argv.
#[test]
fn the_daemon_is_listed_as_mj_daemon_run() {
    let storage = upgrade_storage();
    let output = mj_core::subprocess::run_with_input(
        ordinary_startup_command(&storage).env("XDG_RUNTIME_DIR", storage.path()),
        &[],
    )
    .unwrap();
    assert!(
        output.status.success(),
        "{}",
        String::from_utf8_lossy(&output.stderr)
    );
    let metadata: mj_client::daemon::DaemonMetadata =
        serde_json::from_slice(&fs::read(storage.path().join("data/daemon.json")).unwrap())
            .unwrap();
    let command_line = fs::read(format!("/proc/{}/cmdline", metadata.pid)).unwrap();
    let arguments = command_line
        .split(|byte| *byte == 0)
        .take(2)
        .map(|argument| String::from_utf8_lossy(argument).into_owned())
        .collect::<Vec<_>>();
    assert_eq!(arguments, ["mj", "daemon-run"]);
}

#[cfg(unix)]
fn start_host_daemon(storage: &common::DaemonStorage) -> mj_client::daemon::DaemonMetadata {
    let mut command = upgrade_command(storage);
    common::AgentIsolation::under(storage.path()).apply(&mut command);
    let (status, output) = run_client_with_deadline(
        command
            .env("RUST_LOG", "info")
            .env("XDG_RUNTIME_DIR", storage.path())
            .args(["daemon", "endpoint", "--json"]),
        &storage.path().join("start-client.log"),
    );
    assert!(status.success(), "{output}");
    serde_json::from_slice(&fs::read(storage.path().join("data/daemon.json")).unwrap()).unwrap()
}

#[cfg(unix)]
fn daemon_waiter_pid(daemon_pid: u32) -> u32 {
    let daemon = sysinfo::Pid::from_u32(daemon_pid);
    let mut system = sysinfo::System::new();
    system.refresh_processes(sysinfo::ProcessesToUpdate::Some(&[daemon]), true);
    system.process(daemon).unwrap().parent().unwrap().as_u32()
}

#[cfg(unix)]
fn wait_for_daemon_exit_test(mut ready: impl FnMut() -> bool, failure: &str) {
    use std::time::{Duration, Instant};
    let deadline = Instant::now() + Duration::from_secs(10);
    while !ready() {
        assert!(Instant::now() < deadline, "{failure}");
        std::thread::sleep(Duration::from_millis(20));
    }
}
#[cfg(unix)]
fn wait_for_manual_daemon_ready(mut ready: impl FnMut() -> bool, failure: &str) {
    use std::time::{Duration, Instant};
    let deadline = Instant::now() + Duration::from_secs(30);
    while !ready() {
        assert!(Instant::now() < deadline, "{failure}");
        std::thread::sleep(Duration::from_millis(20));
    }
}

#[cfg(unix)]
fn daemon_diagnostic_log(data: &std::path::Path, pid: u32) -> std::path::PathBuf {
    fs::read_dir(data.join("logs"))
        .unwrap()
        .map(|entry| entry.unwrap().path())
        .find(|path| {
            path.file_name()
                .and_then(|name| name.to_str())
                .and_then(mj_core::logging::parse_daemon_log_name)
                .is_some_and(|name| name.pid == Some(pid) && !name.crashed)
        })
        .unwrap()
}

#[cfg(unix)]
// Hard-won: #1644: a daemon disappeared without its OS exit status being captured.
#[test]
fn daemon_waiter_records_sigkill_and_successor_reports_it_once() {
    use mj_core::daemon_exit::{daemon_exits_dir, read_daemon_exit_record};

    let storage = upgrade_storage();
    let data = storage.path().join("data");
    let previous = start_host_daemon(&storage);
    let waiter_pid = daemon_waiter_pid(previous.pid);
    let launch: mj_core::daemon_exit::DaemonLaunch = serde_json::from_slice(
        &fs::read(mj_core::config::DataLayout::at(&data).daemon_launch_sidecar()).unwrap(),
    )
    .unwrap();
    assert_eq!(launch.pid, previous.pid);
    assert!(mj_client::daemon::process_is_alive(waiter_pid));
    let previous_log = daemon_diagnostic_log(&data, previous.pid);

    // SAFETY: This PID belongs to the daemon the isolated fixture just started.
    assert_eq!(
        unsafe { libc::kill(previous.pid.try_into().unwrap(), libc::SIGKILL) },
        0
    );
    let path = daemon_exits_dir(&data).join(format!("launch-{}.json", launch.launch_id));
    wait_for_daemon_exit_test(
        || !mj_client::daemon::process_is_alive(waiter_pid),
        "the waiter lingered after the daemon was killed",
    );
    let record = read_daemon_exit_record(&path).unwrap();
    assert_eq!(record.pid, previous.pid);
    assert_eq!(record.waiter_pid, Some(waiter_pid));
    assert_eq!(record.launch_id.as_deref(), Some(launch.launch_id.as_str()));
    assert_eq!(record.exit_code, None);
    assert_eq!(record.signal, Some(libc::SIGKILL));
    assert_eq!(record.signal_name.as_deref(), Some("SIGKILL"));
    assert_eq!(record.core_dumped, Some(false));

    let successor = start_host_daemon(&storage);
    let log = fs::read_to_string(daemon_diagnostic_log(&data, successor.pid)).unwrap();
    let warnings = log
        .lines()
        .filter(|line| line.contains("terminated by signal SIGKILL (9)"))
        .collect::<Vec<_>>();
    assert_eq!(warnings.len(), 1, "{log}");
    for field in [
        "WARN",
        "signal=9",
        "signal_name=\"SIGKILL\"",
        "core_dumped=false",
    ] {
        assert!(
            warnings[0].contains(field),
            "missing {field}: {}",
            warnings[0]
        );
    }
    let archived_log = previous_log
        .file_name()
        .and_then(|name| name.to_str())
        .and_then(|name| mj_core::logging::crashed_daemon_log_name(name, Some(&launch.launch_id)))
        .map(|name| previous_log.with_file_name(name))
        .unwrap();
    assert!(!previous_log.exists());
    assert!(archived_log.exists());
    assert!(!path.exists());
}

#[cfg(unix)]
fn assert_stop_waits_for_waiter(storage: &common::DaemonStorage, daemon_pid: u32, waiter_pid: u32) {
    use std::process::Stdio;
    use std::time::{Duration, Instant};

    struct ResumeWaiter(u32);
    impl Drop for ResumeWaiter {
        fn drop(&mut self) {
            // SAFETY: this is the waiter started by this isolated test.
            unsafe { libc::kill(self.0 as libc::pid_t, libc::SIGCONT) };
        }
    }
    // SAFETY: this is the waiter started by this isolated test.
    assert_eq!(
        unsafe { libc::kill(waiter_pid as libc::pid_t, libc::SIGSTOP) },
        0
    );
    let resume = ResumeWaiter(waiter_pid);
    let log_path = storage.path().join("stop-client.log");
    let log = fs::File::create(&log_path).unwrap();
    let mut stop = upgrade_command(storage)
        .args(["daemon", "stop"])
        .stdout(Stdio::null())
        .stderr(Stdio::from(log))
        .spawn()
        .unwrap();
    let deadline = Instant::now() + Duration::from_secs(20);
    loop {
        let output = fs::read_to_string(&log_path).unwrap();
        if output.contains("waiting for the daemon exit waiter") {
            break;
        }
        assert!(
            stop.try_wait().unwrap().is_none(),
            "stop exited before waiting: {output}"
        );
        assert!(
            Instant::now() < deadline,
            "stop never reported waiting: {output}"
        );
        std::thread::yield_now();
    }
    assert!(!mj_client::daemon::process_is_alive(daemon_pid));
    assert!(
        stop.try_wait().unwrap().is_none(),
        "stop returned before its waiter exited"
    );
    drop(resume);
    let deadline = Instant::now() + Duration::from_secs(20);
    while mj_client::daemon::process_is_alive(waiter_pid) {
        assert!(Instant::now() < deadline, "waiter did not exit");
        std::thread::yield_now();
    }
    let status = stop.wait().unwrap();
    assert!(
        status.success(),
        "{}",
        fs::read_to_string(log_path).unwrap()
    );
}

#[cfg(unix)]
#[test]
fn daemon_startup_does_not_wait_for_previous_exit_waiter() {
    assert_daemon_startup_does_not_wait_for_previous_exit_waiter(false);
}

#[cfg(unix)]
#[test]
fn daemon_startup_host_fallback_does_not_wait_for_previous_exit_waiter() {
    assert_daemon_startup_does_not_wait_for_previous_exit_waiter(true);
}

#[cfg(unix)]
fn assert_daemon_startup_does_not_wait_for_previous_exit_waiter(fallback: bool) {
    use std::process::Stdio;
    use std::time::{Duration, Instant};

    struct ResumeWaiter(u32);
    impl Drop for ResumeWaiter {
        fn drop(&mut self) {
            // SAFETY: the test created this waiter in its isolated instance.
            unsafe { libc::kill(self.0 as libc::pid_t, libc::SIGCONT) };
        }
    }
    let storage = upgrade_storage();
    let previous = start_host_daemon(&storage);
    let launch: mj_core::daemon_exit::DaemonLaunch =
        serde_json::from_slice(&fs::read(storage.path().join("data/daemon-launch")).unwrap())
            .unwrap();
    let waiter = daemon_waiter_pid(previous.pid);
    // SAFETY: both PIDs belong to the isolated daemon started by this test.
    assert_eq!(
        unsafe { libc::kill(waiter as libc::pid_t, libc::SIGSTOP) },
        0
    );
    let resume = ResumeWaiter(waiter);
    assert_eq!(
        unsafe { libc::kill(previous.pid as libc::pid_t, libc::SIGKILL) },
        0
    );
    wait_for_daemon_exit_test(
        || !mj_client::daemon::process_is_alive(previous.pid),
        "old daemon did not exit",
    );
    let log_path = storage.path().join("successor-client.log");
    let log = fs::File::create(&log_path).unwrap();
    let mut command = upgrade_command(&storage);
    if fallback {
        fs::write(
            storage.path().join("config/config.toml"),
            "version = 1\n[phone]\nenabled = false\n[daemon]\nruntime = \"podman\"\n",
        )
        .unwrap();
        let bin = storage.path().join("fake-bin");
        fs::create_dir(&bin).unwrap();
        mj_core::test_hooks::install_fake_command(&bin, "podman", "exit 1");
        let path = std::env::join_paths(std::iter::once(bin).chain(std::env::split_paths(
            &std::env::var_os("PATH").unwrap_or_default(),
        )))
        .unwrap();
        command.env("PATH", path);
    }
    let mut successor = command
        .env("XDG_RUNTIME_DIR", storage.path())
        .args(["daemon", "endpoint", "--json"])
        .stdout(Stdio::null())
        .stderr(Stdio::from(log))
        .spawn()
        .unwrap();
    let deadline = Instant::now() + Duration::from_secs(20);
    let status = loop {
        if let Some(status) = successor.try_wait().unwrap() {
            break status;
        }
        assert!(
            Instant::now() < deadline,
            "successor waited for old waiter: {}",
            fs::read_to_string(&log_path).unwrap()
        );
        std::thread::yield_now();
    };
    assert!(
        status.success(),
        "{}",
        fs::read_to_string(&log_path).unwrap()
    );
    assert!(
        mj_client::daemon::process_is_alive(waiter),
        "old waiter should remain paused"
    );
    let metadata: mj_client::daemon::DaemonMetadata =
        serde_json::from_slice(&fs::read(storage.path().join("data/daemon.json")).unwrap())
            .unwrap();
    assert_ne!(metadata.pid, previous.pid);
    drop(resume);
    wait_for_daemon_exit_test(
        || !mj_client::daemon::process_is_alive(waiter),
        "old waiter did not finish",
    );
    let exit = storage
        .path()
        .join("data/daemon-exits")
        .join(format!("launch-{}.json", launch.launch_id));
    let record = mj_core::daemon_exit::read_daemon_exit_record(&exit).unwrap();
    assert_eq!(record.launch_id.as_deref(), Some(launch.launch_id.as_str()));
    let (status, output) = run_client_with_deadline(
        upgrade_command(&storage).args(["daemon", "stop"]),
        &storage.path().join("stop-successor.log"),
    );
    assert!(status.success(), "{output}");
    if fallback {
        fs::write(
            storage.path().join("config/config.toml"),
            "version = 1\n[phone]\nenabled = false\n",
        )
        .unwrap();
    }
    let next = start_host_daemon(&storage);
    let log = fs::read_to_string(daemon_diagnostic_log(
        &storage.path().join("data"),
        next.pid,
    ))
    .unwrap();
    assert!(
        log.contains(&launch.launch_id),
        "late exit was not attributed to its launch: {log}"
    );
    assert!(!exit.exists());
}

#[cfg(unix)]
#[test]
fn daemon_startup_without_launch_id_keeps_manual_launch_compatible() {
    use std::process::Stdio;

    let storage = upgrade_storage();
    let data = storage.path().join("data");
    let mut daemon = upgrade_command(&storage)
        .arg("daemon-run")
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .spawn()
        .unwrap();
    wait_for_manual_daemon_ready(
        || data.join("daemon.json").exists(),
        "manual daemon did not publish metadata",
    );
    assert!(!data.join("daemon-launches").exists());
    let (status, output) = run_client_with_deadline(
        upgrade_command(&storage).args(["daemon", "endpoint", "--json"]),
        &storage.path().join("manual-endpoint.log"),
    );
    assert!(status.success(), "{output}");
    let (status, output) = run_client_with_deadline(
        upgrade_command(&storage).args(["daemon", "stop"]),
        &storage.path().join("manual-stop.log"),
    );
    assert!(status.success(), "{output}");
    assert!(daemon.wait().unwrap().success());
}

#[cfg(unix)]
#[test]
fn daemon_startup_keeps_another_live_waiter_without_blocking() {
    use std::os::unix::process::CommandExt;
    use std::process::Stdio;

    struct TestWaiter(Option<std::process::Child>);
    impl Drop for TestWaiter {
        fn drop(&mut self) {
            if let Some(mut child) = self.0.take() {
                // SAFETY: the test created this process group for the fixture.
                unsafe { libc::kill(-(child.id() as libc::pid_t), libc::SIGKILL) };
                let _ = child.wait();
            }
        }
    }
    let storage = upgrade_storage();
    let data = storage.path().join("data");
    let layout = mj_core::config::DataLayout::at(&data);
    fs::create_dir_all(layout.daemon_launches_dir()).unwrap();
    let id = "b".repeat(64);
    let waiter_path = layout.daemon_launch_waiter_lock(&id);
    fs::File::create(&waiter_path).unwrap();
    let marker = storage.path().join("old-waiter-child");
    let mut command = upgrade_command(&storage);
    command
        .args(["daemon-wait-exit", "--exit-dir"])
        .arg(data.join("daemon-exits"))
        .args([
            "--launch-id",
            &id,
            "--",
            "/bin/sh",
            "-c",
            "printf '%s' \"$$\" > \"$1\"; exec /bin/sleep 120",
            "old-waiter",
        ])
        .arg(&marker)
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .process_group(0);
    let mut old = TestWaiter(Some(command.spawn().unwrap()));
    wait_for_daemon_exit_test(
        || {
            fs::read_to_string(&marker)
                .ok()
                .and_then(|text| text.parse::<i32>().ok())
                .is_some()
        },
        "old waiter did not start its child",
    );
    let old_child: i32 = fs::read_to_string(&marker).unwrap().parse().unwrap();
    let daemon = start_host_daemon(&storage);
    assert!(waiter_path.exists(), "cleanup removed a live waiter's lock");
    let file = fs::OpenOptions::new()
        .read(true)
        .write(true)
        .open(&waiter_path)
        .unwrap();
    assert!(matches!(
        file.try_lock(),
        Err(std::fs::TryLockError::WouldBlock)
    ));
    assert_stop_waits_for_waiter(&storage, daemon.pid, daemon_waiter_pid(daemon.pid));
    // SAFETY: the marker names the child started by this fixture's waiter.
    assert_eq!(unsafe { libc::kill(old_child, libc::SIGTERM) }, 0);
    assert!(old.0.take().unwrap().wait().unwrap().success());
}

#[cfg(unix)]
#[test]
fn daemon_stop_ignores_a_predecessors_sidecar_for_a_manual_daemon() {
    use std::process::Stdio;

    let storage = upgrade_storage();
    let data = storage.path().join("data");
    let layout = mj_core::config::DataLayout::at(&data);
    fs::create_dir_all(layout.daemon_launches_dir()).unwrap();
    let id = "c".repeat(64);
    let file = fs::OpenOptions::new()
        .create_new(true)
        .read(true)
        .write(true)
        .open(layout.daemon_launch_waiter_lock(&id))
        .unwrap();
    file.try_lock().unwrap();
    let _predecessor = mj_core::file_lock::FileLock::new(file);
    let mut daemon = upgrade_command(&storage)
        .arg("daemon-run")
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .spawn()
        .unwrap();
    wait_for_manual_daemon_ready(
        || layout.daemon_json().exists(),
        "manual daemon did not publish metadata",
    );
    let metadata: mj_client::daemon::DaemonMetadata =
        serde_json::from_slice(&fs::read(layout.daemon_json()).unwrap()).unwrap();
    let (status, output) = run_client_with_deadline(
        upgrade_command(&storage).args(["daemon", "endpoint", "--json"]),
        &storage.path().join("manual-endpoint.log"),
    );
    assert!(status.success(), "{output}");
    let old = mj_core::daemon_exit::DaemonLaunch {
        pid: metadata.pid,
        launch_id: id,
        log_file: None,
    };
    mj_core::config::atomic_write(
        &layout.daemon_launch_sidecar(),
        &serde_json::to_vec(&old).unwrap(),
    )
    .unwrap();
    let (status, output) = run_client_with_deadline(
        upgrade_command(&storage).args(["daemon", "stop"]),
        &storage.path().join("manual-stop.log"),
    );
    assert!(status.success(), "{output}");
    assert!(
        !output.contains("waiting for the daemon exit waiter"),
        "{output}"
    );
    assert!(layout.daemon_launch_sidecar().exists());
    assert!(daemon.wait().unwrap().success());
}

#[cfg(unix)]
#[test]
fn daemon_startup_rejects_launch_after_client_is_killed() {
    use std::process::Stdio;
    use std::time::{Duration, Instant};

    const CHILD: &str = "MJ_TEST_KILLED_LAUNCH_CLIENT";
    let id = "a".repeat(64);
    if let Some(root) = std::env::var_os(CHILD) {
        let root = std::path::PathBuf::from(root);
        let layout = mj_core::config::DataLayout::at(root.join("data"));
        fs::create_dir_all(layout.daemon_launches_dir()).unwrap();
        let startup = fs::OpenOptions::new()
            .create(true)
            .truncate(false)
            .read(true)
            .write(true)
            .open(layout.daemon_start_lock())
            .unwrap();
        startup.try_lock().unwrap();
        let _startup = mj_core::file_lock::FileLock::new(startup);
        let admission = fs::OpenOptions::new()
            .create_new(true)
            .read(true)
            .write(true)
            .open(layout.daemon_launch_lock(&id))
            .unwrap();
        admission.try_lock().unwrap();
        let _admission = mj_core::file_lock::FileLock::new(admission);
        fs::File::create(layout.daemon_launch_waiter_lock(&id)).unwrap();
        fs::write(root.join("launch-held"), b"ready").unwrap();
        loop {
            std::thread::park();
        }
    }
    let storage = upgrade_storage();
    let data = storage.path().join("data");
    let mut launcher = Command::new(std::env::current_exe().unwrap())
        .args([
            "--exact",
            "daemon_startup_rejects_launch_after_client_is_killed",
        ])
        .env(CHILD, storage.path())
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .spawn()
        .unwrap();
    let deadline = Instant::now() + Duration::from_secs(20);
    while !storage.path().join("launch-held").exists() {
        assert!(
            launcher.try_wait().unwrap().is_none(),
            "launch client exited before admission"
        );
        assert!(
            Instant::now() < deadline,
            "launch client did not acquire admission"
        );
        std::thread::yield_now();
    }
    // SAFETY: this child holds the isolated launch and startup locks.
    assert_eq!(
        unsafe { libc::kill(launcher.id() as libc::pid_t, libc::SIGKILL) },
        0
    );
    assert!(!launcher.wait().unwrap().success());
    let (status, output) = run_client_with_deadline(
        upgrade_command(&storage)
            .args(["daemon-wait-exit", "--exit-dir"])
            .arg(data.join("daemon-exits"))
            .args(["--launch-id", &id, "--"])
            .arg(env!("CARGO_BIN_EXE_mj"))
            .arg("daemon-run"),
        &storage.path().join("dead-launch-waiter.log"),
    );
    assert!(status.success(), "{output}");
    assert!(output.contains("daemon launch was superseded"), "{output}");
    assert!(!data.join("daemon.json").exists());
    assert!(!data.join("daemon-exits").exists());
    let daemon = start_host_daemon(&storage);
    assert!(
        !mj_core::config::DataLayout::at(&data)
            .daemon_launch_lock(&id)
            .exists()
    );
    let (status, output) = run_client_with_deadline(
        upgrade_command(&storage).args(["daemon", "stop"]),
        &storage.path().join("stop-after-dead-launch.log"),
    );
    assert!(status.success(), "{output}");
    assert!(!mj_client::daemon::process_is_alive(daemon.pid));
}

#[cfg(unix)]
#[test]
fn daemon_stop_reports_already_stopped_after_a_daemon_crash() {
    let storage = upgrade_storage();
    let daemon = start_host_daemon(&storage);
    // SAFETY: this PID is the daemon started in the isolated test instance.
    assert_eq!(
        unsafe { libc::kill(daemon.pid as libc::pid_t, libc::SIGKILL) },
        0
    );
    wait_for_daemon_exit_test(
        || !mj_client::daemon::process_is_alive(daemon.pid),
        "crashed daemon did not exit",
    );
    let (status, output) = run_client_with_deadline(
        upgrade_command(&storage).args(["daemon", "stop"]),
        &storage.path().join("stop-after-crash.log"),
    );
    assert!(status.success(), "{output}");
    assert!(output.contains("already stopped"), "{output}");
    assert!(
        !output.contains("exit waiter could not be confirmed"),
        "{output}"
    );
}

#[cfg(unix)]
#[test]
fn daemon_stop_force_reports_hung_process_without_waiting_for_waiter() {
    struct KillDaemon(libc::pid_t);
    impl Drop for KillDaemon {
        fn drop(&mut self) {
            // SAFETY: the PID belongs to this fixture's stopped daemon.
            unsafe { libc::kill(self.0, libc::SIGKILL) };
        }
    }
    let storage = upgrade_storage();
    let daemon = start_host_daemon(&storage);
    let pid = daemon.pid as libc::pid_t;
    let cleanup = KillDaemon(pid);
    // SAFETY: the daemon belongs to this isolated fixture.
    assert_eq!(unsafe { libc::kill(pid, libc::SIGSTOP) }, 0);
    let (status, output) = run_client_with_deadline(
        upgrade_command(&storage).args(["daemon", "stop"]),
        &storage.path().join("hung-graceful-stop.log"),
    );
    assert!(!status.success(), "{output}");
    assert!(output.contains("did not acknowledge"), "{output}");
    assert!(output.contains("--force"), "{output}");
    let (status, output) = run_client_with_deadline(
        upgrade_command(&storage).args(["daemon", "stop", "--force"]),
        &storage.path().join("hung-stop.log"),
    );
    drop(cleanup);
    assert!(!status.success(), "{output}");
    assert!(output.contains(&daemon.pid.to_string()), "{output}");
    assert!(output.contains("still running"), "{output}");
    assert!(
        !output.contains("waiting for the daemon exit waiter"),
        "{output}"
    );
}

#[cfg(unix)]
#[test]
fn daemon_stop_absent_revokes_launch_before_late_daemon() {
    let storage = upgrade_storage();
    let data = storage.path().join("data");
    let layout = mj_core::config::DataLayout::at(&data);
    fs::create_dir_all(layout.daemon_launches_dir()).unwrap();
    let id = "d".repeat(64);
    let admission = fs::File::create(layout.daemon_launch_lock(&id)).unwrap();
    admission.lock().unwrap();
    let (status, output) = run_client_with_deadline(
        upgrade_command(&storage).args(["daemon", "stop"]),
        &storage.path().join("absent-stop.log"),
    );
    assert!(status.success(), "{output}");
    assert!(!layout.daemon_launch_lock(&id).exists());
    let (status, output) = run_client_with_deadline(
        upgrade_command(&storage).args(["daemon-run", "--launch-id", &id]),
        &storage.path().join("late-daemon.log"),
    );
    assert_eq!(status.code(), Some(76), "{output}");
    assert!(!layout.daemon_json().exists());
}

#[cfg(unix)]
#[test]
fn daemon_stop_with_corrupt_launch_sidecar_still_stops() {
    let storage = upgrade_storage();
    let daemon = start_host_daemon(&storage);
    let layout = mj_core::config::DataLayout::at(storage.path().join("data"));
    fs::write(layout.daemon_launch_sidecar(), b"invalid json").unwrap();
    let (status, output) = run_client_with_deadline(
        upgrade_command(&storage).args(["daemon", "stop"]),
        &storage.path().join("corrupt-sidecar-stop.log"),
    );
    assert!(status.success(), "{output}");
    assert!(
        !output.contains("could not identify the daemon exit waiter"),
        "{output}"
    );
    assert!(!mj_client::daemon::process_is_alive(daemon.pid));
}

#[cfg(unix)]
#[test]
fn daemon_startup_duplicate_waiter_exits_without_queueing() {
    use std::process::Stdio;
    const FIXTURE: &str = "MJ_TEST_SERVICE_WAITER_LOCK";
    let id = "c".repeat(64);
    if let Some(root) = std::env::var_os(FIXTURE) {
        let root = std::path::PathBuf::from(root);
        let layout = mj_core::config::DataLayout::at(root.join("data"));
        let file = fs::OpenOptions::new()
            .read(true)
            .write(true)
            .open(layout.daemon_launch_waiter_lock(&id))
            .unwrap();
        file.lock().unwrap();
        fs::write(root.join("service-locked"), b"ready").unwrap();
        loop {
            std::thread::park();
        }
    }
    let storage = upgrade_storage();
    let data = storage.path().join("data");
    let layout = mj_core::config::DataLayout::at(&data);
    fs::create_dir_all(layout.daemon_launches_dir()).unwrap();
    let admission = fs::File::create(layout.daemon_launch_lock(&id)).unwrap();
    admission.lock().unwrap();
    fs::File::create(layout.daemon_launch_waiter_lock(&id)).unwrap();
    let mut service = Command::new(std::env::current_exe().unwrap())
        .args([
            "--exact",
            "daemon_startup_duplicate_waiter_exits_without_queueing",
        ])
        .env(FIXTURE, storage.path())
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .spawn()
        .unwrap();
    wait_for_daemon_exit_test(
        || storage.path().join("service-locked").exists(),
        "service did not acquire waiter lock",
    );
    let log_path = storage.path().join("fallback-waiter.log");
    let log = fs::File::create(&log_path).unwrap();
    let mut fallback = upgrade_command(&storage)
        .args(["daemon-wait-exit", "--exit-dir"])
        .arg(data.join("daemon-exits"))
        .args(["--launch-id", &id, "--"])
        .arg(env!("CARGO_BIN_EXE_mj"))
        .arg("daemon-run")
        .stdout(Stdio::null())
        .stderr(Stdio::from(log))
        .spawn()
        .unwrap();
    wait_for_daemon_exit_test(
        || fallback.try_wait().unwrap().is_some(),
        "duplicate waiter did not exit",
    );
    service.kill().unwrap();
    service.wait().unwrap();
    assert!(!data.join("daemon.json").exists());
    admission.unlock().unwrap();
}

#[cfg(unix)]
#[test]
fn daemon_stop_rejects_stale_waiters() {
    let storage = upgrade_storage();
    let data = storage.path().join("data");
    let daemon = start_host_daemon(&storage);
    let waiter = sysinfo::Pid::from_u32(daemon_waiter_pid(daemon.pid));
    let mut system = sysinfo::System::new();
    system.refresh_processes_specifics(
        sysinfo::ProcessesToUpdate::Some(&[waiter]),
        true,
        sysinfo::ProcessRefreshKind::new().with_cmd(sysinfo::UpdateKind::OnlyIfNotSet),
    );
    let args = system.process(waiter).unwrap().cmd();
    let token = args
        .windows(2)
        .find(|pair| pair[0] == "--launch-id")
        .unwrap()[1]
        .to_string_lossy()
        .into_owned();
    assert!(
        !data
            .join("daemon-launches")
            .join(format!("launch-{token}.lock"))
            .exists()
    );
    let marker = storage.path().join("unexpected-daemon");
    let run_waiter = |log: &str| {
        let mut command = upgrade_command(&storage);
        command
            .args(["daemon-wait-exit", "--exit-dir"])
            .arg(data.join("daemon-exits"))
            .args([
                "--launch-id",
                &token,
                "--",
                "/bin/sh",
                "-c",
                "touch \"$1\"",
                "test",
            ])
            .arg(&marker);
        run_client_with_deadline(&mut command, &storage.path().join(log))
    };
    let (status, output) = run_client_with_deadline(
        upgrade_command(&storage).args(["daemon", "stop"]),
        &storage.path().join("stop-client.log"),
    );
    assert!(status.success(), "{output}");
    assert!(!mj_client::daemon::process_is_alive(daemon.pid));
    let (status, output) = run_waiter("stale-waiter.log");
    assert!(status.success(), "{output}");
    assert!(!data.join("daemon.json").exists());
    assert!(!data.join("daemon-exits").exists());
    assert!(!marker.exists());
    let (status, output) = run_client_with_deadline(
        upgrade_command(&storage).args(["daemon", "stop"]),
        &storage.path().join("stop-after-stale.log"),
    );
    assert!(status.success(), "{output}");

    let successor = start_host_daemon(&storage);
    let old_waiter = mj_core::config::DataLayout::at(&data).daemon_launch_waiter_lock(&token);
    assert!(
        !old_waiter.exists(),
        "completed waiter's lock was not cleaned"
    );
    let (status, output) = run_waiter("cleaned-waiter.log");
    assert!(status.success(), "{output}");

    assert!(!marker.exists());
    let (status, output) = run_client_with_deadline(
        upgrade_command(&storage).args(["daemon", "stop"]),
        &storage.path().join("stop-successor.log"),
    );
    assert!(status.success(), "{output}");
    assert!(!mj_client::daemon::process_is_alive(successor.pid));
}

#[cfg(unix)]
#[test]
fn clean_daemon_stop_writes_no_exit_record_or_successor_warning() {
    use mj_core::daemon_exit::daemon_exits_dir;

    let storage = upgrade_storage();
    let data = storage.path().join("data");
    let previous = start_host_daemon(&storage);
    let waiter_pid = daemon_waiter_pid(previous.pid);
    assert_stop_waits_for_waiter(&storage, previous.pid, waiter_pid);
    assert!(!daemon_exits_dir(&data).exists());
    let successor = start_host_daemon(&storage);
    let log = fs::read_to_string(daemon_diagnostic_log(&data, successor.pid)).unwrap();
    assert!(!log.contains("previous_pid="), "{log}");
    assert!(!log.contains("did not shut down cleanly"), "{log}");
    assert!(daemon_diagnostic_log(&data, previous.pid).is_file());
}

#[cfg(unix)]
#[test]
fn losing_the_daemon_store_lock_exits_with_75_and_writes_no_exit_record() {
    use mj_core::daemon_exit::{STORE_OWNED_EXIT_CODE, daemon_exits_dir};

    let storage = upgrade_storage();
    let owner = start_host_daemon(&storage);
    let (status, output) = run_client_with_deadline(
        upgrade_command(&storage).arg("daemon-run"),
        &storage.path().join("manual-daemon.log"),
    );
    assert_eq!(status.code(), Some(STORE_OWNED_EXIT_CODE), "{output}");
    assert!(
        output.contains("another Mjolnir controller is already using"),
        "{output}"
    );

    let exit_dir = daemon_exits_dir(&storage.path().join("data"));
    let (status, output) = run_client_with_deadline(
        upgrade_command(&storage)
            .args(["daemon-wait-exit", "--exit-dir"])
            .arg(&exit_dir)
            .args(["--", env!("CARGO_BIN_EXE_mj"), "daemon-run"]),
        &storage.path().join("losing-waiter.log"),
    );
    assert!(status.success(), "{output}");
    assert!(
        output.contains("another Mjolnir controller is already using"),
        "{output}"
    );
    assert!(!exit_dir.exists());
    assert!(mj_client::daemon::process_is_alive(owner.pid));
}

#[cfg(unix)]
#[test]
fn daemon_waiter_ignores_shutdown_signals_and_records_a_nonzero_exit() {
    use mj_core::daemon_exit::{daemon_exits_dir, read_daemon_exit_record};

    let storage = upgrade_storage();
    let data = storage.path().join("data");
    let exit_dir = daemon_exits_dir(&data);
    let child_marker = storage.path().join("child-pid");
    let waiter = upgrade_command(&storage)
        .args(["daemon-wait-exit", "--exit-dir"])
        .arg(&exit_dir)
        .args([
            "--",
            "/bin/sh",
            "-c",
            r#"echo "$$" > "$1"; read -r line; exit 23"#,
            "daemon-fixture",
        ])
        .arg(&child_marker)
        .stdin(std::process::Stdio::piped())
        .spawn()
        .unwrap();
    let waiter_pid = waiter.id();
    let mut waiter = OldDaemon(waiter);
    let mut child_pid = None;
    wait_for_daemon_exit_test(
        || {
            child_pid = fs::read_to_string(&child_marker)
                .ok()
                .and_then(|text| text.trim().parse::<u32>().ok());
            child_pid.is_some()
        },
        "the waiter did not launch its child",
    );
    let child_pid = child_pid.unwrap();
    for signal in [libc::SIGINT, libc::SIGTERM, libc::SIGHUP] {
        // SAFETY: The waiter is the test's child. Its child is blocked on stdin.
        assert_eq!(
            unsafe { libc::kill(waiter_pid.try_into().unwrap(), signal) },
            0
        );
    }
    drop(waiter.0.stdin.take());

    let mut status = None;
    wait_for_daemon_exit_test(
        || {
            status = waiter.0.try_wait().unwrap();
            status.is_some()
        },
        "the waiter did not reap its child",
    );
    assert!(status.unwrap().success());
    let record = read_daemon_exit_record(&exit_dir.join(format!("{child_pid}.json"))).unwrap();
    assert_eq!(record.pid, child_pid);
    assert_eq!(record.waiter_pid, Some(waiter_pid));
    assert_eq!(record.exit_code, Some(23));
    assert_eq!(record.signal, None);
    assert!(
        !data.join("logs").exists(),
        "the waiter opened a process log"
    );
}

#[cfg(target_os = "linux")]
#[test]
fn the_daemon_launch_moves_from_the_caller_to_its_own_user_scope() {
    let Some(runtime_dir) = std::env::var_os("XDG_RUNTIME_DIR") else {
        eprintln!("skipping systemd user scope test without XDG_RUNTIME_DIR");
        return;
    };
    // SAFETY: geteuid only reads the caller's effective user ID.
    let user_subtree = format!("/user@{}.service/", unsafe { libc::geteuid() });
    let parent_cgroups = fs::read_to_string("/proc/self/cgroup").unwrap();
    if !mj_harness_install::login_environment::account_name().is_ok_and(|user| {
        std::path::Path::new("/var/lib/systemd/linger")
            .join(user)
            .is_file()
    }) {
        eprintln!("skipping systemd user scope test without lingering");
        return;
    }
    let mut probe = Command::new("systemd-run");
    probe.args([
        "--user",
        "--scope",
        "--quiet",
        "--collect",
        "--",
        "/bin/true",
    ]);
    if !std::path::Path::new(&runtime_dir)
        .join("systemd/private")
        .exists()
        || !mj_core::subprocess::run_with_input(&mut probe, &[])
            .is_ok_and(|output| output.status.success())
    {
        eprintln!("skipping systemd user scope test without a reachable user manager");
        return;
    }

    let storage = upgrade_storage();
    fs::write(
        storage.path().join("config/config.toml"),
        r#"version = 18
[phone]
enabled = false
[targets.podman]
kind = "podman"
pull_policy = "never"
[targets.docker]
kind = "docker"
pull_policy = "never"
"#,
    )
    .unwrap();
    let mut command = upgrade_command(&storage);
    common::AgentIsolation::under(storage.path()).apply(&mut command);
    let output =
        mj_core::subprocess::run_with_input(command.args(["daemon", "endpoint", "--json"]), &[])
            .unwrap();
    assert!(
        output.status.success(),
        "{}",
        String::from_utf8_lossy(&output.stderr)
    );
    let metadata: mj_client::daemon::DaemonMetadata =
        serde_json::from_slice(&fs::read(storage.path().join("data/daemon.json")).unwrap())
            .unwrap();
    let cgroups = fs::read_to_string(format!("/proc/{}/cgroup", metadata.pid)).unwrap();
    assert!(cgroups.contains(&user_subtree), "{cgroups}");
    assert_ne!(
        cgroups, parent_cgroups,
        "daemon inherited the caller's unit"
    );
    let command_line = fs::read(format!("/proc/{}/cmdline", metadata.pid)).unwrap();
    assert_eq!(
        command_line.split(|byte| *byte == 0).nth(1),
        Some(b"daemon-run".as_slice())
    );
}

#[test]
fn the_loopback_api_is_ready_with_phone_access_disabled() {
    mj_daemon::server::install_rustls_crypto_provider();
    use mj_client::daemon::{
        DaemonClient, DaemonMetadata, WebViewerStatus, api_endpoint_path_in, read_api_endpoint_from,
    };
    use mj_client::web::WebViewerAccess;

    let storage = upgrade_storage();
    let data = storage.path().join("data");
    let daemon_path = data.join("daemon.json");
    let api_path = api_endpoint_path_in(&data);
    let run = |args: &[&str]| {
        let output =
            mj_core::subprocess::run_with_input(upgrade_command(&storage).args(args), &[]).unwrap();
        assert!(
            output.status.success(),
            "{}",
            String::from_utf8_lossy(&output.stderr)
        );
        String::from_utf8(output.stdout).unwrap()
    };

    let api_info = run(&["api-info", "--json"]);
    let metadata: DaemonMetadata =
        serde_json::from_slice(&fs::read(&daemon_path).unwrap()).unwrap();
    let endpoint = read_api_endpoint_from(&api_path).unwrap().unwrap();
    let base_url = format!("http://{}/api/v1", endpoint.address);
    let info: serde_json::Value = serde_json::from_str(&api_info).unwrap();
    assert_eq!(info["base_url"], base_url);
    assert!(endpoint.address.ip().is_loopback());
    assert_eq!(endpoint.pid, metadata.pid);
    assert_eq!(endpoint.protocol_version, metadata.protocol_version);
    assert!(
        endpoint.token != metadata.token,
        "TCP and HTTP secrets must differ"
    );
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        assert_eq!(
            fs::metadata(&api_path).unwrap().permissions().mode() & 0o777,
            0o600
        );
    }

    let persisted_token = fs::read_to_string(data.join("api-token")).unwrap();
    assert!(run(&["api-token"]).trim() == persisted_token.trim());
    assert!(endpoint.token != persisted_token.trim());

    tokio::runtime::Runtime::new().unwrap().block_on(async {
        let mut daemon = DaemonClient::connect(metadata).await.unwrap();
        assert_eq!(
            daemon.identity().await.unwrap().instance_id,
            endpoint.instance_id
        );
        let terminal = mj_client::http::HttpDaemonClient::new(
            format!("http://{}", endpoint.address),
            &endpoint.token,
        )
        .unwrap();
        assert!(matches!(
            terminal.web_access().await.unwrap(),
            WebViewerAccess::Unavailable(_)
        ));
        assert_eq!(
            daemon.status().await.unwrap().phone_status,
            WebViewerStatus::Disabled
        );

        let http = reqwest::Client::builder().no_proxy().build().unwrap();
        for (route, token, status) in [
            ("options", &endpoint.token, reqwest::StatusCode::OK),
            ("options", &persisted_token, reqwest::StatusCode::OK),
            (
                "settings",
                &endpoint.token,
                reqwest::StatusCode::UNAUTHORIZED,
            ),
        ] {
            let response = http
                .get(format!("{base_url}/{route}"))
                .bearer_auth(token.trim())
                .send()
                .await
                .unwrap();
            assert_eq!(response.status(), status, "{route}");
        }
    });
    run(&["daemon", "stop"]);
    assert!(!daemon_path.exists());
    assert!(read_api_endpoint_from(&api_path).unwrap().is_none());
}

#[test]
fn daemon_api_token_override_honors_nonempty_values() {
    for token in ["selected-http-token", ""] {
        let storage = upgrade_storage();
        let output = mj_core::subprocess::run_with_input(
            upgrade_command(&storage)
                .args(["api-info", "--json"])
                .env("MJ_DAEMON_API_TOKEN", token),
            &[],
        )
        .unwrap();
        assert!(
            output.status.success(),
            "{}",
            String::from_utf8_lossy(&output.stderr)
        );
        let path = mj_client::daemon::api_endpoint_path_in(&storage.path().join("data"));
        let endpoint = mj_client::daemon::read_api_endpoint_from(&path)
            .unwrap()
            .unwrap();
        if token.is_empty() {
            assert_eq!(endpoint.token.len(), 64);
            assert!(endpoint.token.bytes().all(|byte| byte.is_ascii_hexdigit()));
        } else {
            assert_eq!(endpoint.token, token);
        }
        let stopped = mj_core::subprocess::run_with_input(
            upgrade_command(&storage).args(["daemon", "stop"]),
            &[],
        )
        .unwrap();
        assert!(
            stopped.status.success(),
            "{}",
            String::from_utf8_lossy(&stopped.stderr)
        );
    }
}

/// A replacement daemon is a new start, and a client proves that from the
/// daemon alone: no PID, no `/proc`, and the same answer on every platform.
#[test]
fn a_daemon_reports_a_fresh_identity_for_each_start() {
    fn identity(storage: &common::DaemonStorage) -> mj_client::daemon::DaemonIdentity {
        use mj_client::daemon::{api_endpoint_path_in, read_api_endpoint_from};

        let data = storage.path().join("data");
        let metadata: mj_client::daemon::DaemonMetadata =
            serde_json::from_slice(&fs::read(data.join("daemon.json")).unwrap()).unwrap();
        let runtime = tokio::runtime::Runtime::new().unwrap();
        runtime.block_on(async {
            let mut client = mj_client::daemon::DaemonClient::connect(metadata.clone())
                .await
                .unwrap();
            let identity = client.identity().await.unwrap();
            assert_eq!(identity.build_version, metadata.build_version);
            assert_eq!(identity.placement, mj_client::daemon::DaemonPlacement::Host);
            assert!(!identity.instance_id.is_empty());
            // Stored settings come from the daemon, not the file.
            let endpoint = read_api_endpoint_from(&api_endpoint_path_in(&data))
                .unwrap()
                .unwrap();
            assert_eq!(endpoint.instance_id, identity.instance_id);
            let http = mj_client::http::HttpDaemonClient::new(
                format!("http://{}", endpoint.address),
                &endpoint.token,
            )
            .unwrap();
            assert!(!http.config().await.unwrap().phone.enabled);
            identity
        })
    }

    let storage = upgrade_storage();
    let output =
        mj_core::subprocess::run_with_input(&mut ordinary_startup_command(&storage), &[]).unwrap();
    assert!(
        output.status.success(),
        "{}",
        String::from_utf8_lossy(&output.stderr)
    );
    let before = identity(&storage);

    let output = mj_core::subprocess::run_with_input(
        upgrade_command(&storage).args(["daemon", "restart"]),
        &[],
    )
    .unwrap();
    assert!(
        output.status.success(),
        "{}",
        String::from_utf8_lossy(&output.stderr)
    );
    let after = identity(&storage);
    assert_ne!(
        before.instance_id, after.instance_id,
        "a restarted daemon must report a new start identity"
    );
}

#[cfg(target_os = "linux")]
// Hard-won: 92b39c9da: suspending the launcher's session deleted the daemon's working directory.
#[test]
fn daemon_working_directory_survives_removal_of_the_launching_checkout() {
    let storage = upgrade_storage();
    let home = storage.path().join("home");
    let checkout = storage.path().join("checkout");
    fs::create_dir(&home).unwrap();
    fs::create_dir(&checkout).unwrap();
    fs::write(home.join(".gitconfig"), "[user]\nname = Test User\n").unwrap();
    let output = mj_core::subprocess::run_with_input(
        ordinary_startup_command(&storage)
            .env("HOME", &home)
            .current_dir(&checkout),
        &[],
    )
    .unwrap();
    assert!(
        output.status.success(),
        "{}",
        String::from_utf8_lossy(&output.stderr)
    );
    let metadata: mj_client::daemon::DaemonMetadata =
        serde_json::from_slice(&fs::read(storage.path().join("data/daemon.json")).unwrap())
            .unwrap();
    let daemon_cwd = std::path::PathBuf::from(format!("/proc/{}/cwd", metadata.pid));
    fs::remove_dir(&checkout).unwrap();
    let output = mj_core::subprocess::run_with_input(
        Command::new("git")
            .args(["config", "--global", "--includes", "--null", "--list"])
            .env("HOME", &home)
            .current_dir(&daemon_cwd),
        &[],
    )
    .unwrap();
    assert!(
        output.status.success(),
        "{}",
        String::from_utf8_lossy(&output.stderr)
    );
    assert_eq!(fs::read_link(daemon_cwd).unwrap(), home);
}

#[test]
fn ordinary_startup_migrates_an_old_store_without_a_daemon() {
    let storage = upgrade_storage();
    let path = old_store(&storage);
    let output =
        mj_core::subprocess::run_with_input(&mut ordinary_startup_command(&storage), &[]).unwrap();
    assert!(
        output.status.success(),
        "{}",
        String::from_utf8_lossy(&output.stderr)
    );
    assert_upgraded(&path);
}

#[test]
fn daemon_cleans_legacy_activity_history_without_removing_session_transcripts() {
    use std::time::{Duration, Instant};

    let storage = upgrade_storage();
    let path = current_store(&storage);
    let mut connection = rusqlite::Connection::open(&path).unwrap();
    connection.execute_batch(
        "PRAGMA foreign_keys=ON;
         INSERT INTO session_contexts(session_id,bundle_id,created_at) VALUES ('kept','project','now');
         INSERT INTO sessions(session_id,title,harness_kind,last_profile,target_template_id,state,updated_at)
             VALUES ('kept','Kept transcript','codex','codex','podman','stopped','now');
         INSERT INTO environments(environment_id,owner_session_id,phase,placement_json)
             VALUES ('kept','kept','active','{\"target_template_id\":\"podman\",\"bundle_id\":\"project\"}');
         INSERT INTO environment_bindings(session_id,environment_id) VALUES ('kept','kept');
         INSERT INTO materialized_sessions(session_id) VALUES ('kept');
         INSERT INTO materialized_transcript_items(session_id,stable_id,position,created_at_ms,last_changed_at_ms,body_json)
             VALUES ('kept','user:1',1,1,1,'{\"kind\":\"user\",\"content\":[]}');"
    ).unwrap();
    let tx = connection.transaction().unwrap();
    for _ in 0..2_003 {
        tx.execute("INSERT INTO api_events(session_id,recorded_at_ms,body) VALUES ('kept',1,?1)",
            [r#"{"type":"activity_changed","data":{"activity":{"state":"running","details":null,"is_idle":false,"waiting_for_input":false,"capacity_retry":false}}}"#]).unwrap();
    }
    let durable = r#"{"type":"session_fault","data":{"reason":"startup_failed","message":"keep this","command_id":null}}"#;
    tx.execute(
        "INSERT INTO api_events(session_id,recorded_at_ms,body) VALUES ('kept',1,?1)",
        [durable],
    )
    .unwrap();
    tx.commit().unwrap();

    let output =
        mj_core::subprocess::run_with_input(&mut ordinary_startup_command(&storage), &[]).unwrap();
    assert!(
        output.status.success(),
        "{}",
        String::from_utf8_lossy(&output.stderr)
    );
    let deadline = Instant::now() + Duration::from_secs(20);
    loop {
        let activity: u64 = connection.query_row(
            "SELECT count(*) FROM api_events WHERE json_extract(body,'$.type')='activity_changed'",
            [], |row| row.get(0),
        ).unwrap();
        if activity == 0 {
            break;
        }
        assert!(
            Instant::now() < deadline,
            "daemon left {activity} historical activity events"
        );
        std::thread::sleep(Duration::from_millis(25));
    }
    let kept: String = connection
        .query_row("SELECT body FROM api_events WHERE seq=2004", [], |row| {
            row.get(0)
        })
        .unwrap();
    assert_eq!(kept, durable);
    let transcript: String = connection.query_row(
        "SELECT body_json FROM materialized_transcript_items WHERE session_id='kept' AND stable_id='user:1'",
        [], |row| row.get(0),
    ).unwrap();
    assert_eq!(transcript, r#"{"kind":"user","content":[]}"#);
    let frontier: u64 = connection
        .query_row(
            "SELECT seq FROM sqlite_sequence WHERE name='api_events'",
            [],
            |row| row.get(0),
        )
        .unwrap();
    assert_eq!(frontier, 2_004);
}

/// A real process holding the old writer lock, speaking only the frozen
/// management protocol. It deliberately cannot migrate its store. Running
/// the new CLI must retire it before opening a current reader.
#[test]
fn old_daemon_fixture() {
    use mj_client::daemon::*;
    let Ok(version) = std::env::var("MJ_TEST_OLD_DAEMON_VERSION") else {
        return;
    };
    let _guard = mj_controller::controller::ControllerStoreGuard::acquire().unwrap();
    let runtime = tokio::runtime::Runtime::new().unwrap();
    runtime.block_on(async {
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let protocol_version: u32 = std::env::var("MJ_TEST_OLD_PROTOCOL").unwrap().parse().unwrap();
        // Every daemon of the current protocol answers `Identity`, and clients
        // treat a failed one as a failure. A daemon of an older protocol is
        // never asked.
        let identity = (protocol_version == PROTOCOL_VERSION).then(|| DaemonIdentity {
            instance_id: format!("upgrade-fixture-{}", std::process::id()),
            build_version: version.clone(),
            placement: DaemonPlacement::Host,
        });
        let metadata = DaemonMetadata {
            protocol_version,
            pid: std::process::id(),
            address: listener.local_addr().unwrap(),
            token: "isolated-upgrade-fixture".into(),
            started_at: chrono::Utc::now().to_rfc3339(),
            build_version: version,
            instance_id: String::new(),
            placement: DaemonPlacement::Host,
        };
        fs::write(metadata_path(), serde_json::to_vec(&metadata).unwrap()).unwrap();
        let stop = tokio_util::sync::CancellationToken::new();
        let mut connections = tokio::task::JoinSet::new();
        loop {
            tokio::select! {
                _ = stop.cancelled() => break,
                Some(result) = connections.join_next(), if !connections.is_empty() => result.unwrap(),
                accepted = listener.accept() => {
                    let (mut stream, _) = accepted.unwrap();
                    let stop = stop.clone();
                    let identity = identity.clone();
                    connections.spawn(async move {
                        while let Ok(request) = read_frame::<RequestEnvelope>(&mut stream).await {
                            let busy = std::env::var_os("MJ_TEST_UPGRADE_BUSY_FILE")
                                .is_some_and(|path| std::path::Path::new(&path).exists());
                            if matches!(request.action, DaemonAction::PrepareUpgrade) && busy {
                                let path = std::path::PathBuf::from(std::env::var_os("MJ_TEST_UPGRADE_BUSY_FILE").unwrap());
                                fs::write(path.with_extension("observed"), "waiting").unwrap();
                            }
                            // A daemon that predates `UpgradeBlockers` cannot
                            // decode the frame: it fails the request and drops
                            // the connection. The client must fall back to the
                            // notice that names no work.
                            // A current daemon names its blockers.
                            let blockers = std::env::var("MJ_TEST_UPGRADE_BLOCKERS").ok();
                            if matches!(request.action, DaemonAction::UpgradeBlockers) && blockers.is_none() { break; }
                            let stopping = matches!(request.action, DaemonAction::Stop)
                                || (matches!(request.action, DaemonAction::PrepareUpgrade) && !busy);
                            let reply = match request.action {
                                DaemonAction::Ping => DaemonReply::Pong,
                                DaemonAction::UpgradeBlockers => DaemonReply::UpgradeBlockers(
                                    blockers.iter().flat_map(|named| named.split('|')).map(str::to_owned).collect(),
                                ),
                                DaemonAction::Stop => {
                                    assert!(!busy, "automatic upgrade cancelled accepted work");
                                    DaemonReply::Done
                                }
                                DaemonAction::PrepareUpgrade => if busy { DaemonReply::UpgradePending } else { DaemonReply::Done },
                                DaemonAction::Identity => match &identity {
                                    Some(identity) => DaemonReply::Identity(identity.clone()),
                                    None => break,
                                },
                                // A daemon from before `Configuration` cannot
                                // decode the frame: it drops the connection.
                                // Clients must treat that as an unknown
                                // answer, not as a reason to keep asking.
                                other => panic!("new client reused the old daemon: {other:?}"),
                            };
                            write_frame(&mut stream, &ResponseEnvelope {
                                protocol_version: request.protocol_version,
                                request_id: request.request_id,
                                result: Ok(reply),
                            }).await.unwrap();
                            if stopping { stop.cancel(); break; }
                        }
                    });
                }
            }
        }
        connections.abort_all();
        while let Some(result) = connections.join_next().await {
            if let Err(error) = result { assert!(error.is_cancelled(), "{error}"); }
        }
        fs::remove_file(metadata_path()).unwrap();
    });
}

#[test]
fn automatic_upgrade_waits_for_work_then_migrates_without_another_invocation() {
    use std::time::{Duration, Instant};
    let storage = upgrade_storage();
    let path = old_store(&storage);
    let busy = storage.path().join("work-in-flight");
    fs::write(&busy, "accepted work").unwrap();
    let mut old = OldDaemon(
        Command::new(std::env::current_exe().unwrap())
            .args(["--exact", "old_daemon_fixture", "--nocapture"])
            // The database fixture below still has the 2.15.0 schema.
            .env("MJ_TEST_OLD_DAEMON_VERSION", "2.21.0")
            .env(
                "MJ_TEST_OLD_PROTOCOL",
                mj_client::daemon::PROTOCOL_VERSION.to_string(),
            )
            .env("MJ_TEST_UPGRADE_BUSY_FILE", &busy)
            .env("MJ_INSTANCE", "upgrade-test")
            .env("MJ_DATA_DIR", storage.path().join("data"))
            .env("MJ_CONFIG_DIR", storage.path().join("config"))
            .stdin(std::process::Stdio::null())
            .spawn()
            .unwrap(),
    );
    let deadline = Instant::now() + Duration::from_secs(30);
    while !storage.path().join("data/daemon.json").exists() {
        assert!(Instant::now() < deadline);
        std::thread::sleep(Duration::from_millis(10));
    }
    std::thread::scope(|scope| {
        let upgrade = scope.spawn(|| {
            mj_core::subprocess::run_with_input(&mut ordinary_startup_command(&storage), &[])
                .unwrap()
        });
        while !busy.with_extension("observed").exists() {
            assert!(
                Instant::now() < deadline,
                "client did not ask for safe handoff"
            );
            std::thread::sleep(Duration::from_millis(10));
        }
        assert!(old.0.try_wait().unwrap().is_none());
        let db = rusqlite::Connection::open(&path).unwrap();
        assert_eq!(
            db.query_row("PRAGMA user_version", [], |row| row.get::<_, i64>(0))
                .unwrap(),
            43,
            "migration must wait for the old writer's work"
        );
        drop(db);
        fs::remove_file(&busy).unwrap();
        let output = upgrade.join().unwrap();
        assert!(
            output.status.success(),
            "{}",
            String::from_utf8_lossy(&output.stderr)
        );
    });
    assert!(old.0.wait().unwrap().success());
    assert_upgraded(&path);
}

// Hard-won: #1457: a `daemon.json` left by a daemon that died with its host made the client wait forever for a handoff nothing could accept.
#[test]
fn a_record_whose_daemon_died_does_not_block_the_upgrade() {
    let current = mj_client::daemon::PROTOCOL_VERSION;
    // An older release, an older protocol, and a protocol this client cannot
    // speak: none of them has a process behind it.
    for (version, protocol) in [
        ("2.21.0", current),
        ("2.21.0", current - 1),
        ("999.0.0", current + 1),
    ] {
        let storage = upgrade_storage();
        let path = current_store(&storage);
        // An address that refused connections a moment ago, and the id of a
        // process that has exited.
        let address = std::net::TcpListener::bind("127.0.0.1:0")
            .unwrap()
            .local_addr()
            .unwrap();
        let mut gone = Command::new(env!("CARGO_BIN_EXE_mj"))
            .arg("--version")
            .stdout(std::process::Stdio::null())
            .spawn()
            .unwrap();
        gone.wait().unwrap();
        let stale = mj_client::daemon::DaemonMetadata {
            protocol_version: protocol,
            pid: gone.id(),
            address,
            token: "died-with-the-host".into(),
            started_at: chrono::Utc::now().to_rfc3339(),
            build_version: version.into(),
            instance_id: String::new(),
            placement: mj_client::daemon::DaemonPlacement::Host,
        };
        let metadata_path = storage.path().join("data/daemon.json");
        fs::write(&metadata_path, serde_json::to_vec(&stale).unwrap()).unwrap();
        let log = storage.path().join("client.log");
        let (status, output) =
            run_client_with_deadline(&mut ordinary_startup_command(&storage), &log);
        assert!(status.success(), "{version}/{protocol}: {output}");
        let started: mj_client::daemon::DaemonMetadata =
            serde_json::from_slice(&fs::read(&metadata_path).unwrap()).unwrap();
        assert_ne!(started.token, stale.token, "{version}/{protocol}");
        assert!(
            started.build_version.starts_with(mj_build_id::BUILD_ID),
            "{}",
            started.build_version
        );
        assert!(path.exists());
    }
}

// Hard-won: #1457: a daemon that died while the client waited for it to accept the handoff left the client waiting for ever.
#[test]
fn a_daemon_that_dies_during_the_handoff_wait_is_replaced() {
    use std::time::{Duration, Instant};
    let storage = upgrade_storage();
    current_store(&storage);
    let busy = storage.path().join("work-in-flight");
    fs::write(&busy, "accepted work").unwrap();
    let old = OldDaemon(
        Command::new(std::env::current_exe().unwrap())
            .args(["--exact", "old_daemon_fixture", "--nocapture"])
            .env("MJ_TEST_OLD_DAEMON_VERSION", "2.21.0")
            .env(
                "MJ_TEST_OLD_PROTOCOL",
                mj_client::daemon::PROTOCOL_VERSION.to_string(),
            )
            .env("MJ_TEST_UPGRADE_BUSY_FILE", &busy)
            .env("MJ_INSTANCE", "upgrade-test")
            .env("MJ_DATA_DIR", storage.path().join("data"))
            .env("MJ_CONFIG_DIR", storage.path().join("config"))
            .stdin(std::process::Stdio::null())
            .spawn()
            .unwrap(),
    );
    let deadline = Instant::now() + Duration::from_secs(30);
    let metadata_path = storage.path().join("data/daemon.json");
    while !metadata_path.exists() {
        assert!(Instant::now() < deadline, "fixture did not become ready");
        std::thread::sleep(Duration::from_millis(10));
    }
    let stale: mj_client::daemon::DaemonMetadata =
        serde_json::from_slice(&fs::read(&metadata_path).unwrap()).unwrap();
    let log = storage.path().join("client.log");
    let (status, output) = std::thread::scope(|scope| {
        let mut command = ordinary_startup_command(&storage);
        let log = &log;
        let client = scope.spawn(move || run_client_with_deadline(&mut command, log));
        while !busy.with_extension("observed").exists() {
            assert!(
                Instant::now() < deadline,
                "client did not ask for safe handoff"
            );
            std::thread::sleep(Duration::from_millis(10));
        }
        // Killed, not stopped: the record stays and the store guard is
        // released by the operating system.
        drop(old);
        client.join().unwrap()
    });
    assert!(status.success(), "{output}");
    let started: mj_client::daemon::DaemonMetadata =
        serde_json::from_slice(&fs::read(&metadata_path).unwrap()).unwrap();
    assert_ne!(started.token, stale.token);
}

// Hard-won: #1457: a container daemon's store guard is in its volume, so a free host guard and an unanswered ping made a live, busy container daemon look gone.
#[cfg(unix)]
#[test]
fn a_container_daemon_that_does_not_answer_is_not_replaced() {
    use mj_client::daemon::{CONTAINER_OWNER_SCHEMA, ContainerDaemonRecord};
    use std::time::{Duration, Instant};
    let storage = upgrade_storage();
    current_store(&storage);
    // A busy container daemon: its endpoint takes connections and answers none.
    let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    let address = listener.local_addr().unwrap();
    listener.set_nonblocking(true).unwrap();
    let mut connections = Vec::new();
    // A container daemon's record: PID 0, an older build, and no host store
    // guard, which lives in the container's volume.
    let stale = mj_client::daemon::DaemonMetadata {
        protocol_version: mj_client::daemon::PROTOCOL_VERSION,
        pid: 0,
        address,
        token: "busy-in-its-container".into(),
        started_at: chrono::Utc::now().to_rfc3339(),
        build_version: "2.21.0".into(),
        instance_id: String::new(),
        placement: mj_client::daemon::DaemonPlacement::Host,
    };
    let metadata_path = storage.path().join("data/daemon.json");
    fs::write(&metadata_path, serde_json::to_vec(&stale).unwrap()).unwrap();
    let record = ContainerDaemonRecord {
        api_address: None,
        api_token: None,
        schema: CONTAINER_OWNER_SCHEMA,
        protocol_version: Some(stale.protocol_version),
        runtime: mj_core::config::DaemonRuntime::Podman,
        container_id: "busy-container-id".into(),
        container_name: "busy-container".into(),
        address: stale.address,
        token: stale.token.clone(),
        started_at: stale.started_at.clone(),
    };
    fs::write(
        storage.path().join("data/daemon-container.json"),
        serde_json::to_vec(&record).unwrap(),
    )
    .unwrap();

    let tools = storage.path().join("bin");
    fs::create_dir(&tools).unwrap();
    mj_core::test_hooks::install_fake_command(
        &tools,
        "podman",
        r#"
case "$*" in
  'ps --all --no-trunc --filter id=busy-container-id --format {{.ID}}') echo busy-container-id ;;
  'inspect --format={{.State.Running}} busy-container-id') echo true ;;
  'top busy-container-id args') printf 'COMMAND\nsleep infinity\n/opt/mjolnir/mj daemon-run\n' ;;
  *) exit 64 ;;
esac
"#,
    );
    let path = std::iter::once(tools)
        .chain(std::env::split_paths(&std::env::var_os("PATH").unwrap()))
        .collect::<Vec<_>>();
    let log = storage.path().join("client.log");
    let mut command = ordinary_startup_command(&storage);
    command
        .env("PATH", std::env::join_paths(path).unwrap())
        .stdin(std::process::Stdio::null())
        .stdout(fs::File::create(&log).unwrap())
        .stderr(fs::File::create(&log).unwrap());
    let mut client = command.spawn().unwrap();
    // The client asks again each round. One that took two unanswered pings
    // as absence launched a replacement after its third connection, so the
    // record is checked through several asks beyond that.
    let deadline = Instant::now() + Duration::from_secs(60);
    loop {
        let kept: mj_client::daemon::DaemonMetadata =
            serde_json::from_slice(&fs::read(&metadata_path).unwrap()).unwrap();
        assert_eq!(kept.token, stale.token, "the record was replaced");
        loop {
            match listener.accept() {
                Ok((stream, _)) => connections.push(stream),
                Err(error) if error.kind() == std::io::ErrorKind::WouldBlock => break,
                Err(error) => panic!("accept the fixture client's connection: {error}"),
            }
        }
        if connections.len() >= 6 {
            break;
        }
        assert!(
            client.try_wait().unwrap().is_none(),
            "the client gave up: {}",
            fs::read_to_string(&log).unwrap_or_default()
        );
        assert!(
            Instant::now() < deadline,
            "the client did not keep asking the daemon"
        );
        std::thread::sleep(Duration::from_millis(50));
    }
    client.kill().unwrap();
    client.wait().unwrap();
}

#[test]
fn concurrent_clients_replace_obsolete_daemons_once_and_reuse_the_winner() {
    use std::time::{Duration, Instant};
    // Same protocol, changed protocol, and a development build whose version
    // did not change: all must converge without a restart command or stdin.
    let older_build = same_release_build('a', Some(-86_400));
    for (version, protocol, needs_migration) in [
        ("2.21.0", mj_client::daemon::PROTOCOL_VERSION, true),
        ("2.21.0", mj_client::daemon::PROTOCOL_VERSION - 1, true),
        (
            env!("CARGO_PKG_VERSION"),
            mj_client::daemon::PROTOCOL_VERSION,
            true,
        ),
        // Identical release, wire protocol and schema, from a build that
        // published no revision: every such daemon predates build ordering,
        // so it is the older build.
        (
            env!("CARGO_PKG_VERSION"),
            mj_client::daemon::PROTOCOL_VERSION,
            false,
        ),
        // Identical release, wire protocol and schema, built from a commit a
        // day older than this client's.
        (
            older_build.as_str(),
            mj_client::daemon::PROTOCOL_VERSION,
            false,
        ),
        ("2.21.0", mj_client::daemon::PROTOCOL_VERSION, false),
    ] {
        let storage = upgrade_storage();
        let path = if needs_migration {
            old_store(&storage)
        } else {
            current_store(&storage)
        };
        let mut old = OldDaemon(
            Command::new(std::env::current_exe().unwrap())
                .args(["--exact", "old_daemon_fixture", "--nocapture"])
                .env("MJ_TEST_OLD_DAEMON_VERSION", version)
                .env("MJ_TEST_OLD_PROTOCOL", protocol.to_string())
                .env("MJ_INSTANCE", "upgrade-test")
                .env("MJ_DATA_DIR", storage.path().join("data"))
                .env("MJ_CONFIG_DIR", storage.path().join("config"))
                .stdin(std::process::Stdio::null())
                .spawn()
                .unwrap(),
        );
        let metadata_path = storage.path().join("data/daemon.json");
        let deadline = Instant::now() + Duration::from_secs(15);
        while !metadata_path.exists() {
            assert!(old.0.try_wait().unwrap().is_none(), "fixture exited");
            assert!(Instant::now() < deadline, "fixture did not become ready");
            std::thread::sleep(Duration::from_millis(20));
        }
        let outputs = std::thread::scope(|scope| {
            let clients: Vec<_> = (0..3)
                .map(|index| {
                    let mut command = ordinary_startup_command(&storage);
                    let log = storage.path().join(format!("client-{index}.log"));
                    scope.spawn(move || run_client_with_deadline(&mut command, &log))
                })
                .collect();
            clients
                .into_iter()
                .map(|client| client.join().unwrap())
                .collect::<Vec<_>>()
        });
        for (status, log) in outputs {
            assert!(status.success(), "{version}/{protocol}: {log}");
        }
        assert!(old.0.wait().unwrap().success());
        assert_upgraded(&path);
        let metadata: mj_client::daemon::DaemonMetadata =
            serde_json::from_slice(&fs::read(&metadata_path).unwrap()).unwrap();
        assert_ne!(metadata.pid, old.0.id());
        assert!(
            metadata.build_version.starts_with(mj_build_id::BUILD_ID),
            "{}",
            metadata.build_version
        );
        let output =
            mj_core::subprocess::run_with_input(&mut ordinary_startup_command(&storage), &[])
                .unwrap();
        assert!(output.status.success());
        let reused: mj_client::daemon::DaemonMetadata =
            serde_json::from_slice(&fs::read(metadata_path).unwrap()).unwrap();
        assert_eq!(reused.pid, metadata.pid, "a ready daemon must be reused");
    }
}

#[test]
#[cfg(any(target_os = "linux", target_os = "macos"))]
fn a_different_same_version_build_cannot_replace_an_incompatible_store_owner() {
    use std::time::{Duration, Instant};
    let storage = upgrade_storage();
    let path = current_store(&storage);
    let db = rusqlite::Connection::open(&path).unwrap();
    db.execute_batch(
        "UPDATE schema_compatibility SET minimum_compatible_version = 900;
         INSERT INTO schema_migrations VALUES (900, 'test');
         PRAGMA user_version = 900;",
    )
    .unwrap();
    drop(db);
    let mut old = OldDaemon(
        Command::new(std::env::current_exe().unwrap())
            .args(["--exact", "old_daemon_fixture", "--nocapture"])
            .env("MJ_TEST_OLD_DAEMON_VERSION", env!("CARGO_PKG_VERSION"))
            .env(
                "MJ_TEST_OLD_PROTOCOL",
                mj_client::daemon::PROTOCOL_VERSION.to_string(),
            )
            .env("MJ_INSTANCE", "upgrade-test")
            .env("MJ_DATA_DIR", storage.path().join("data"))
            .env("MJ_CONFIG_DIR", storage.path().join("config"))
            .stdin(std::process::Stdio::null())
            .spawn()
            .unwrap(),
    );
    let metadata_path = storage.path().join("data/daemon.json");
    let deadline = Instant::now() + Duration::from_secs(15);
    while !metadata_path.exists() {
        assert!(old.0.try_wait().unwrap().is_none(), "fixture exited");
        assert!(Instant::now() < deadline, "fixture did not become ready");
        std::thread::sleep(Duration::from_millis(20));
    }
    let (status, log) = run_client_with_deadline(
        &mut ordinary_startup_command(&storage),
        &storage.path().join("refusal.log"),
    );
    assert!(!status.success(), "{log}");
    assert!(log.contains("schema 900"), "{log}");
    assert!(old.0.try_wait().unwrap().is_none(), "owner was stopped");
    let retained: mj_client::daemon::DaemonMetadata =
        serde_json::from_slice(&fs::read(metadata_path).unwrap()).unwrap();
    assert_eq!(retained.pid, old.0.id());
    // Release the fixture owner before DaemonStorage tries a real stop command.
    drop(old);
}

/// An older build of the same release never replaces a newer daemon, nor one
/// whose order it cannot establish (campaign finding U-1: alternating builds
/// each replaced the other). Concurrent older clients all use the daemon and
/// say why, and an explicit restart from the older build refuses the
/// downgrade.
// Hard-won: d7250ce227: Finding U-1 found alternating same-release clients replacing each other indefinitely; this checks an older or unordered build leaves the newer daemon running.
#[test]
fn older_same_release_clients_keep_a_newer_or_unordered_daemon() {
    for (daemon_build, expected) in [
        (
            same_release_build('b', Some(86_400)),
            "The daemon's build is newer, so it keeps running and this client uses it.",
        ),
        // A different revision without a published commit time.
        (
            same_release_build('b', None),
            "Mjolnir cannot tell which build is newer, so the daemon keeps running",
        ),
    ] {
        let storage = upgrade_storage();
        current_store(&storage);
        let output =
            mj_core::subprocess::run_with_input(&mut ordinary_startup_command(&storage), &[])
                .unwrap();
        assert!(
            output.status.success(),
            "{}",
            String::from_utf8_lossy(&output.stderr)
        );
        let metadata_path = storage.path().join("data/daemon.json");
        let mut metadata: mj_client::daemon::DaemonMetadata =
            serde_json::from_slice(&fs::read(&metadata_path).unwrap()).unwrap();
        // The running daemon now presents itself as the other build.
        metadata.build_version = daemon_build.clone();
        mj_core::config::atomic_write(&metadata_path, &serde_json::to_vec(&metadata).unwrap())
            .unwrap();

        let outputs = std::thread::scope(|scope| {
            let clients: Vec<_> = (0..3)
                .map(|index| {
                    let mut command = ordinary_startup_command(&storage);
                    let log = storage.path().join(format!("older-client-{index}.log"));
                    scope.spawn(move || run_client_with_deadline(&mut command, &log))
                })
                .collect();
            clients
                .into_iter()
                .map(|client| client.join().unwrap())
                .collect::<Vec<_>>()
        });
        for (status, log) in outputs {
            assert!(status.success(), "{daemon_build}: {log}");
            assert!(log.contains(expected), "{daemon_build}: {log}");
            // Both builds are named.
            assert!(log.contains(&described_build(&daemon_build)), "{log}");
            assert!(
                log.contains(&described_build(mj_build_id::BUILD_ID)),
                "{log}"
            );
        }
        let kept: mj_client::daemon::DaemonMetadata =
            serde_json::from_slice(&fs::read(&metadata_path).unwrap()).unwrap();
        assert_eq!(kept.pid, metadata.pid, "{daemon_build} was replaced");
        assert_eq!(kept.build_version, daemon_build);

        let (status, log) = run_client_with_deadline(
            upgrade_command(&storage).args(["daemon", "restart"]),
            &storage.path().join("restart.log"),
        );
        let restarted: mj_client::daemon::DaemonMetadata =
            serde_json::from_slice(&fs::read(&metadata_path).unwrap()).unwrap();
        if expected.starts_with("The daemon's build is newer") {
            assert!(!status.success(), "{log}");
            assert!(log.contains("so it was not restarted"), "{log}");
            assert_eq!(restarted.pid, metadata.pid, "restart downgraded the daemon");
        } else {
            // An explicit restart is how a person settles an unknown order.
            assert!(status.success(), "{log}");
            assert_ne!(restarted.pid, metadata.pid);
        }
    }
}

#[test]
fn a_newer_compatible_daemon_and_store_are_reused_without_downgrading() {
    let storage = upgrade_storage();
    let path = current_store(&storage);
    let output =
        mj_core::subprocess::run_with_input(&mut ordinary_startup_command(&storage), &[]).unwrap();
    assert!(output.status.success());
    let metadata_path = storage.path().join("data/daemon.json");
    let mut metadata: mj_client::daemon::DaemonMetadata =
        serde_json::from_slice(&fs::read(&metadata_path).unwrap()).unwrap();
    metadata.build_version = "999.0.0".into();
    mj_core::config::atomic_write(&metadata_path, &serde_json::to_vec(&metadata).unwrap()).unwrap();
    let connection = rusqlite::Connection::open(&path).unwrap();
    connection
        .busy_timeout(std::time::Duration::from_secs(5))
        .unwrap();
    let revision: i64 = connection
        .query_row("PRAGMA user_version", [], |row| row.get(0))
        .unwrap();
    connection
        .execute_batch(&format!(
            "BEGIN IMMEDIATE;
        CREATE TABLE future_feature(value TEXT);
        INSERT INTO future_feature VALUES ('preserved');
        INSERT INTO schema_migrations VALUES ({}, 'test');
        PRAGMA user_version = {};
        COMMIT;",
            revision + 1,
            revision + 1
        ))
        .unwrap();
    let output =
        mj_core::subprocess::run_with_input(&mut ordinary_startup_command(&storage), &[]).unwrap();
    assert!(
        output.status.success(),
        "{}",
        String::from_utf8_lossy(&output.stderr)
    );
    let reused: mj_client::daemon::DaemonMetadata =
        serde_json::from_slice(&fs::read(&metadata_path).unwrap()).unwrap();
    assert_eq!(reused.pid, metadata.pid);
    assert_eq!(
        connection
            .query_row("SELECT value FROM future_feature", [], |row| row
                .get::<_, String>(0))
            .unwrap(),
        "preserved"
    );
    assert_eq!(
        connection
            .query_row("PRAGMA user_version", [], |row| row.get::<_, i64>(0))
            .unwrap(),
        revision + 1
    );
}

// Hard-won: 2a577807ef: An auto-upgraded daemon exited on a newer store while the CLI waited on absent metadata and blamed `daemon.json`; this checks the daemon’s actual startup error reaches the client.
#[test]
fn client_reports_the_daemon_startup_failure_instead_of_a_missing_endpoint() {
    let root = tempfile::tempdir().unwrap();
    let data = root.path().join("data");
    let config = root.path().join("config");
    fs::create_dir_all(&data).unwrap();
    fs::create_dir_all(&config).unwrap();
    fs::write(
        config.join("config.toml"),
        r#"version = 1

[phone]
enabled = false

[profiles.codex]
kind = "codex"
home = "/profiles/codex"
environment = { PATH = "/mjolnir-daemon-startup-test-no-executables" }

[targets.podman]
kind = "local-podman"
image = "ubuntu:24.04"
"#,
    )
    .unwrap();
    let storage = common::DaemonStorage::new(root, config.clone(), data.clone());

    // A store whose compatibility floor lies beyond anything this build knows.
    let connection = rusqlite::Connection::open(data.join("mj.sqlite3")).unwrap();
    connection
        .execute_batch(
            "CREATE TABLE schema_migrations (
                 version INTEGER PRIMARY KEY CHECK(version > 0),
                 applied_at TEXT NOT NULL
             ) STRICT;
             CREATE TABLE schema_compatibility (
                 singleton INTEGER PRIMARY KEY CHECK(singleton = 1),
                 minimum_compatible_version INTEGER NOT NULL
             ) STRICT;
             INSERT INTO schema_migrations(version, applied_at) VALUES (900, 'test');
             INSERT INTO schema_compatibility(singleton, minimum_compatible_version) VALUES (1, 900);
             PRAGMA user_version = 900;",
        )
        .unwrap();
    drop(connection);

    let mut command = Command::new(env!("CARGO_BIN_EXE_mj"));
    common::own_test_daemons(&mut command)
        .args(["interrupt-turn", "--session", "any"])
        .env("MJ_DATA_DIR", &data)
        .env("MJ_CONFIG_DIR", &config);
    let output = mj_core::subprocess::run_with_input(&mut command, &[]).unwrap();
    let stderr = String::from_utf8_lossy(&output.stderr);

    assert!(!output.status.success());
    assert!(
        stderr.contains("exited before it was ready"),
        "the client did not notice the daemon exiting:\n{stderr}"
    );
    assert!(
        stderr.contains("Mjolnir database schema 900"),
        "the client did not relay the daemon's own explanation:\n{stderr}"
    );
    assert!(
        stderr.contains("isolated data directory"),
        "the client did not relay how to run this build anyway:\n{stderr}"
    );
    assert!(
        !stderr.contains("daemon.json"),
        "the client blamed the endpoint the daemon never published:\n{stderr}"
    );
    assert!(!data.join("daemon.json").exists());
    assert!(
        fs::read_dir(data.join("daemon-launches"))
            .unwrap()
            .all(|entry| {
                entry
                    .unwrap()
                    .file_name()
                    .to_string_lossy()
                    .ends_with(".waiter.lock")
            })
    );
    assert!(
        stderr.contains(&data.join("logs").display().to_string()) && stderr.contains("mj-daemon-"),
        "the client did not name the actual daemon log:\n{stderr}"
    );
    drop(storage);
}

/// Launch finding R2-14: `mj new` without `--workspace` started the daemon
/// (1.6 s) only to refuse, while `mj acp` refused without starting one. With
/// no daemon running it now refuses at once, still says the instance has no
/// workspace yet, and leaves no daemon behind.
// Hard-won: af2007c7b0: Launch finding R2-14 found `mj new` start a daemon only to reject a missing workspace; this checks refusal happens before daemon startup.
#[test]
fn new_without_a_workspace_refuses_without_starting_a_daemon() {
    let storage = upgrade_storage();
    let data = storage.path().join("data");
    let project = storage.path().join("project");
    fs::create_dir_all(&project).unwrap();
    let mut command = Command::new(env!("CARGO_BIN_EXE_mj"));
    let output = common::own_test_daemons(&mut command)
        .args(["new", "--profile", "fake", "--project-directory"])
        .arg(&project)
        .env("MJ_DATA_DIR", &data)
        .env("MJ_CONFIG_DIR", storage.path().join("config"))
        .env("MJOLNIR_NO_UPDATE_CHECK", "1")
        .stdin(std::process::Stdio::null())
        .output()
        .unwrap();
    assert!(!output.status.success());
    let stderr = String::from_utf8_lossy(&output.stderr);
    assert!(stderr.contains("--workspace NAME"), "{stderr}");
    assert!(stderr.contains("--target ID"), "{stderr}");
    assert!(stderr.contains("this instance has none yet"), "{stderr}");
    assert!(stderr.contains("mj workspaces create NAME"), "{stderr}");
    assert!(
        !data.join("daemon.json").exists(),
        "refusing must not start the daemon"
    );
}

/// Launch finding R5-9: `mj new --workspace nosuch` started a stopped daemon
/// (3.4 s) only to refuse the name. Like a missing `--workspace` (R2-14), the
/// refusal now comes from the store, and no daemon is left behind.
// Hard-won: 28f472889b: Launch finding R5-9 found `mj new` start a daemon before refusing an unknown workspace; this checks early refusal and no daemon metadata.
#[test]
fn new_with_an_unknown_workspace_refuses_without_starting_a_daemon() {
    let storage = upgrade_storage();
    let data = storage.path().join("data");
    let project = storage.path().join("project");
    fs::create_dir_all(&project).unwrap();
    let mut command = Command::new(env!("CARGO_BIN_EXE_mj"));
    let output = common::own_test_daemons(&mut command)
        .args([
            "new",
            "--workspace",
            "nosuch",
            "--profile",
            "fake",
            "--project-directory",
        ])
        .arg(&project)
        .env("MJ_DATA_DIR", &data)
        .env("MJ_CONFIG_DIR", storage.path().join("config"))
        .env("MJOLNIR_NO_UPDATE_CHECK", "1")
        .stdin(std::process::Stdio::null())
        .output()
        .unwrap();
    assert!(!output.status.success());
    let stderr = String::from_utf8_lossy(&output.stderr);
    assert!(stderr.contains("unknown workspace \"nosuch\""), "{stderr}");
    assert!(stderr.contains("this instance has none yet"), "{stderr}");
    assert!(
        !data.join("daemon.json").exists(),
        "refusing must not start the daemon"
    );
    drop(storage);
}

/// Launch finding R5-9: with a daemon running, `mj acp --workspace nosuch`
/// served, found its input closed, and exited 0 without a word. It now checks
/// the name against the running daemon first and exits 1 with the refusal.
// Hard-won: 28f472889b: Launch finding R5-9 found ACP accept/serve an unknown workspace until session creation; this checks the running-daemon path refuses at startup.
#[test]
fn acp_with_an_unknown_workspace_refuses_at_start_when_a_daemon_is_running() {
    let storage = upgrade_storage();
    let data = storage.path().join("data");
    let config = storage.path().join("config");
    fs::create_dir_all(&data).unwrap();
    mj_controller::database::create_workspace_at(&data.join("mj.sqlite3"), "alpha").unwrap();
    let mut daemon = common::own_test_daemons(&mut Command::new(env!("CARGO_BIN_EXE_mj")))
        .arg("daemon-run")
        .env("MJ_DATA_DIR", &data)
        .env("MJ_CONFIG_DIR", &config)
        .env("MJOLNIR_NO_UPDATE_CHECK", "1")
        .stdin(std::process::Stdio::null())
        .stdout(std::process::Stdio::null())
        .stderr(std::process::Stdio::null())
        .spawn()
        .unwrap();
    // Ready once a management round trip succeeds, not merely once the
    // endpoint file exists.
    let deadline = std::time::Instant::now() + std::time::Duration::from_secs(30);
    loop {
        assert!(
            daemon.try_wait().unwrap().is_none(),
            "the daemon exited before it was ready"
        );
        let mut status = Command::new(env!("CARGO_BIN_EXE_mj"));
        let ready = common::own_test_daemons(&mut status)
            .args(["daemon", "status"])
            .env("MJ_DATA_DIR", &data)
            .env("MJ_CONFIG_DIR", &config)
            .env("MJOLNIR_NO_UPDATE_CHECK", "1")
            .stdin(std::process::Stdio::null())
            .output()
            .unwrap();
        if ready.status.success() && String::from_utf8_lossy(&ready.stdout).contains(" started ") {
            break;
        }
        assert!(
            std::time::Instant::now() < deadline,
            "the daemon never answered"
        );
        std::thread::sleep(std::time::Duration::from_millis(100));
    }

    let mut acp = Command::new(env!("CARGO_BIN_EXE_mj"));
    let output = common::own_test_daemons(&mut acp)
        .args(["acp", "--workspace", "nosuch"])
        .env("MJ_DATA_DIR", &data)
        .env("MJ_CONFIG_DIR", &config)
        .env("MJOLNIR_NO_UPDATE_CHECK", "1")
        .stdin(std::process::Stdio::null())
        .output()
        .unwrap();
    let stderr = String::from_utf8_lossy(&output.stderr).into_owned();
    // Stop and reap the daemon this test started before the storage is
    // removed; an unreaped child would look to the storage's cleanup like a
    // daemon that outlived its stop.
    let mut stop = Command::new(env!("CARGO_BIN_EXE_mj"));
    let _ = common::own_test_daemons(&mut stop)
        .args(["daemon", "stop"])
        .env("MJ_DATA_DIR", &data)
        .env("MJ_CONFIG_DIR", &config)
        .env("MJOLNIR_NO_UPDATE_CHECK", "1")
        .stdin(std::process::Stdio::null())
        .output();
    let _ = daemon.kill();
    let _ = daemon.wait();
    drop(storage);
    assert!(!output.status.success(), "{stderr}");
    assert!(stderr.contains("unknown workspace \"nosuch\""), "{stderr}");
    assert!(stderr.contains("alpha"), "{stderr}");
}

/// A daemon handoff waits only for daemon-owned work. Live, a SessionWiki sync
/// held admission while it walked every native session store, and an ordinary
/// startup of a newer build waited minutes for it. A sync is safe to stop and
/// every daemon runs one at startup, so the handoff must go ahead while one is
/// parked mid-pass, and the old daemon must exit without finishing it.
// Hard-won: c87e5e887f: A live handoff took over 23 seconds because SessionWiki sync held admission; this checks the deferrable sync no longer delays handoff.
// Hard-won: 3b15d8840: store release can precede the old process's final shutdown.
#[cfg(feature = "test-hooks")]
#[test]
fn a_handoff_does_not_wait_for_a_sessionwiki_sync_in_flight() {
    use std::time::{Duration, Instant, SystemTime};
    let storage = upgrade_storage();
    // The web viewer's runtime is what starts the startup sync.
    fs::write(
        storage.path().join("config/config.toml"),
        "version = 1\n[phone]\nenabled = true\nbind = \"127.0.0.1:0\"\ntailscale_detect = false\n",
    )
    .unwrap();
    let hooks = storage.path().join("hooks");
    // The sync walks the native stores under HOME; keep it off the real ones.
    let home = storage.path().join("home");
    fs::create_dir_all(&hooks).unwrap();
    fs::create_dir_all(&home).unwrap();
    // The same build an hour older on disk: same release and commit, so only
    // the executable time orders the two, and this test's client is newer.
    let old_binary = storage.path().join("mj-old");
    fs::copy(env!("CARGO_BIN_EXE_mj"), &old_binary).unwrap();
    fs::File::options()
        .write(true)
        .open(&old_binary)
        .unwrap()
        .set_modified(SystemTime::now() - Duration::from_secs(3600))
        .unwrap();
    let mut old_client = Command::new(&old_binary);
    common::own_test_daemons(&mut old_client)
        .args(["--instance", "upgrade-test", "daemon", "endpoint", "--json"])
        .env("MJ_DATA_DIR", storage.path().join("data"))
        .env("MJ_CONFIG_DIR", storage.path().join("config"))
        .env("MJOLNIR_NO_UPDATE_CHECK", "1")
        .env("HOME", &home)
        .env("MJ_CHAOS_ISOLATED", "1")
        .env("MJ_TEST_HOOK", "sessionwiki_sync_pass")
        .env("MJ_TEST_HOOK_DIR", &hooks);
    let (status, log) = run_client_with_deadline(&mut old_client, &storage.path().join("old.log"));
    assert!(status.success(), "{log}");
    let deadline = Instant::now() + Duration::from_secs(60);
    while !hooks.join("sessionwiki_sync_pass.reached").exists() {
        assert!(
            Instant::now() < deadline,
            "the old daemon did not start its SessionWiki sync"
        );
        std::thread::sleep(Duration::from_millis(20));
    }
    let metadata_path = storage.path().join("data/daemon.json");
    let old: mj_client::daemon::DaemonMetadata =
        serde_json::from_slice(&fs::read(&metadata_path).unwrap()).unwrap();

    let started = Instant::now();
    let mut new_client = ordinary_startup_command(&storage);
    new_client.env("HOME", &home);
    let (status, log) = run_client_with_deadline(&mut new_client, &storage.path().join("new.log"));
    // Store release admits the new daemon before the old runtime finishes
    // shutting down. Keep the sync parked until that process has exited.
    let old_exited = loop {
        if !common::process_exists(old.pid) {
            break true;
        }
        if started.elapsed() >= Duration::from_secs(30) {
            break false;
        }
        std::thread::sleep(Duration::from_millis(20));
    };
    let took = started.elapsed();
    // Release the parked pass whatever happened, so nothing waits on it.
    fs::write(hooks.join("sessionwiki_sync_pass.continue"), "").unwrap();
    assert!(status.success(), "{log}");
    assert!(
        log.contains("replacing the daemon"),
        "the newer client replaced the daemon: {log}"
    );
    assert!(
        took < Duration::from_secs(30),
        "the handoff waited {took:?} for a SessionWiki sync: {log}"
    );
    let new: mj_client::daemon::DaemonMetadata =
        serde_json::from_slice(&fs::read(&metadata_path).unwrap()).unwrap();
    assert_ne!(new.pid, old.pid);
    assert!(
        old_exited,
        "the old daemon exited without finishing its sync"
    );
}

/// While a handoff waits, the client replacing the daemon and a client queued
/// behind it both say what the old daemon is still finishing, with its age,
/// instead of a line that names nothing.
// Hard-won: c87e5e887f: The same handoff stall hid its blocker from clients; this checks each waiting client reports the outstanding SessionWiki sync.
#[test]
fn every_client_waiting_on_a_handoff_names_what_it_waits_for() {
    use std::time::{Duration, Instant};
    let storage = upgrade_storage();
    current_store(&storage);
    let busy = storage.path().join("work-in-flight");
    fs::write(&busy, "accepted work").unwrap();
    let mut old = OldDaemon(
        Command::new(std::env::current_exe().unwrap())
            .args(["--exact", "old_daemon_fixture", "--nocapture"])
            .env("MJ_TEST_OLD_DAEMON_VERSION", "2.21.0")
            .env(
                "MJ_TEST_OLD_PROTOCOL",
                mj_client::daemon::PROTOCOL_VERSION.to_string(),
            )
            .env("MJ_TEST_UPGRADE_BUSY_FILE", &busy)
            .env("MJ_TEST_UPGRADE_BLOCKERS", "session lifecycle (1m 05s)")
            .env("MJ_INSTANCE", "upgrade-test")
            .env("MJ_DATA_DIR", storage.path().join("data"))
            .env("MJ_CONFIG_DIR", storage.path().join("config"))
            .stdin(std::process::Stdio::null())
            .spawn()
            .unwrap(),
    );
    let deadline = Instant::now() + Duration::from_secs(30);
    while !storage.path().join("data/daemon.json").exists() {
        assert!(Instant::now() < deadline, "fixture did not become ready");
        std::thread::sleep(Duration::from_millis(10));
    }
    let named = "session lifecycle (1m 05s)";
    let replacing_log = storage.path().join("replacing.log");
    let queued_log = storage.path().join("queued.log");
    let logs = std::thread::scope(|scope| {
        let replacing = scope.spawn(|| {
            run_client_with_deadline(&mut ordinary_startup_command(&storage), &replacing_log)
        });
        while !busy.with_extension("observed").exists() {
            assert!(
                Instant::now() < deadline,
                "client did not ask for safe handoff"
            );
            std::thread::sleep(Duration::from_millis(10));
        }
        let queued = scope.spawn(|| {
            run_client_with_deadline(&mut ordinary_startup_command(&storage), &queued_log)
        });
        // Both print their first notice after the startup notice delay.
        let deadline = Instant::now() + Duration::from_secs(60);
        while ![&replacing_log, &queued_log]
            .iter()
            .all(|log| fs::read_to_string(log).is_ok_and(|text| text.contains(named)))
        {
            assert!(
                Instant::now() < deadline,
                "a waiting client did not name the blocker: replacing={:?} queued={:?}",
                fs::read_to_string(&replacing_log),
                fs::read_to_string(&queued_log)
            );
            std::thread::sleep(Duration::from_millis(50));
        }
        fs::remove_file(&busy).unwrap();
        [replacing.join().unwrap(), queued.join().unwrap()]
    });
    for (status, log) in logs {
        assert!(status.success(), "{log}");
    }
    let [replacing, queued] = ["replacing.log", "queued.log"]
        .map(|name| fs::read_to_string(storage.path().join(name)).unwrap());
    assert!(
        replacing.contains(&format!("Mjolnir upgrade is waiting for: {named}")),
        "{replacing}"
    );
    assert!(
        queued.contains(&format!(
            "waiting for another client to finish the daemon handoff; the running daemon is finishing: {named}"
        )),
        "{queued}"
    );
    assert!(old.0.wait().unwrap().success());
}

/// `mj review start` reports what the daemon decided. The daemon used to
/// answer 202 as soon as it admitted the action, so the command printed
/// "review started" and exited 0, and the review host's refusal reached only
/// the daemon log. Here the refusal comes from the review host through the
/// daemon's real action loop: a stopped session has no live session for a
/// review to attach to.
// Hard-won: DSH campaign 2026-10-23 (D-9): review start answered accepted before the daemon refused it
#[test]
fn review_start_fails_with_the_reason_the_daemon_refused_it() {
    let storage = upgrade_storage();
    fs::write(
        storage.path().join("config/config.toml"),
        "version = 1\n[phone]\nenabled = true\nbind = \"127.0.0.1:0\"\ntailscale_detect = false\n",
    )
    .unwrap();
    let database = storage.path().join("data/mj.sqlite3");
    fs::create_dir_all(database.parent().unwrap()).unwrap();
    let workspace = mj_controller::database::create_workspace_at(&database, "Review").unwrap();
    let session: mj_core::state::SessionRecord = serde_json::from_value(serde_json::json!({
        "id": "stopped-session", "workspace_id": workspace.id,
        "title": "Stopped session", "harness_kind": "codex",
        "last_profile": "codex", "bundle_id": "review", "target_template_id": "localhost",
        "state": "stopped", "created_at": "2026-10-23T00:00:00Z", "updated_at": "2026-10-23T00:00:00Z"
    }))
    .unwrap();
    let mut state = mj_core::state::State::default();
    state.sessions.insert(session.id.clone(), session);
    mj_controller::database::save_state_to(&database, &state).unwrap();

    let mut client = upgrade_command(&storage);
    common::AgentIsolation::under(storage.path()).apply(&mut client);
    client.args(["review", "start", "--session", "stopped-session"]);
    let (status, log) = run_client_with_deadline(&mut client, &storage.path().join("review.log"));
    assert!(!status.success(), "{log}");
    assert!(
        log.contains("409 Conflict: session stopped-session is not managed; resume the session before requesting review"),
        "{log}"
    );
    assert!(!log.contains("review started"), "{log}");
}

/// Real daemon/control/PTY/harness boundary, including a disconnected login.
// Hard-won: 9952f0845: preparation helpers in their own groups survived a closed login pane
#[cfg(unix)]
#[test]
fn daemon_login_terminal_writes_daemon_profile_and_disconnect_kills_harness_group() {
    for ending in 0..3 {
        daemon_login_cleanup(ending);
    }
}

#[cfg(unix)]
fn daemon_login_cleanup(ending: u8) {
    use mj_client::daemon::login_terminal::{TerminalInput, TerminalOutput};
    use mj_client::daemon::{DaemonMetadata, api_endpoint_path_in, read_api_endpoint_from};
    use mj_client::http::{HttpApiError, HttpDaemonClient};
    use mj_core::config::{Config, HarnessKind, HarnessProfile};
    use std::time::{Duration, Instant};
    let storage = upgrade_storage();
    let user = storage.path().join("user");
    let tools = storage.path().join("tools");
    let home = user.join(".config/opencode");
    fs::create_dir_all(&home).unwrap();
    fs::create_dir_all(&tools).unwrap();
    mj_core::test_hooks::install_fake_command(
        &tools,
        "opencode",
        r#"
if [ "$1 $2" != 'auth login' ]; then exit 1; fi
login_home="$XDG_CONFIG_HOME/opencode"
if [ -e "$login_home/cancel" ]; then
  sleep 600 & child=$!
  printf '%s' "$child" > "$login_home/child"
  printf 'waiting'
  wait
else
  head -c 131072 /dev/zero | tr '\000' x
  printf '\nCode: '
  read -r code
  stty size > "$login_home/size"
  printf '%s' "$code" > "$login_home/credential"
  printf 'saved\n'
fi
"#,
    );
    let path = format!("{}:/usr/bin:/bin", tools.display());
    let mut config = Config::default();
    config.phone.enabled = false;
    let mut profile = HarnessProfile::new(HarnessKind::OpenCode, home.clone());
    profile.environment.insert("PATH".into(), path.clone());
    config.profiles.insert("fixture".into(), profile);
    let preparation = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    preparation.set_nonblocking(true).unwrap();
    let preparation_address = preparation.local_addr().unwrap();
    let after_cancel = storage.path().join("written-after-cancel");
    let helper = storage.path().join("preparation.py");
    let helper_trace = storage.path().join("helper-trace.txt");
    fs::write(
        &helper,
        format!(
            r#"
import os, socket, subprocess
# Say who started this helper. The login's own Node probe is the login's to
# stop; the daemon probes Node too wherever it asks the Claude CLI for usage
# (macOS), and those are the daemon's.
parent = subprocess.run(['ps', '-o', 'pid=,ppid=,pgid=,command=', '-p', str(os.getppid())],
                        capture_output=True, text=True).stdout.strip()
owner = 'login' if ' login ' in parent + ' ' else 'other'
open({trace:?}, 'a').write('helper pid=%d pgid=%d owner=%s parent: %s\n' % (os.getpid(), os.getpgid(0), owner, parent))
s = socket.create_connection(('127.0.0.1', {port}))
s.sendall(('%d %s\n' % (os.getpid(), owner)).encode())
s.recv(1)
if owner == 'login':
    open({output:?}, 'w').write('helper survived cancellation')
"#,
            port = preparation_address.port(),
            output = after_cancel.to_str().unwrap(),
            trace = helper_trace.to_str().unwrap()
        ),
    )
    .unwrap();
    mj_core::test_hooks::install_fake_command(
        &tools,
        "node",
        &format!("exec /usr/bin/python3 '{}'", helper.display()),
    );
    let mut prepared_profile =
        HarnessProfile::new(HarnessKind::Claude, storage.path().join("claude"));
    prepared_profile
        .environment
        .insert("PATH".into(), path.clone());
    prepared_profile
        .environment
        .insert("HOME".into(), user.to_string_lossy().into_owned());
    prepared_profile.environment.insert(
        "XDG_CACHE_HOME".into(),
        storage.path().join("cache").to_string_lossy().into_owned(),
    );
    config
        .profiles
        .insert("preparation".into(), prepared_profile);
    config
        .save_to(&storage.path().join("config/config.toml"))
        .unwrap();
    let mut command = upgrade_command(&storage);
    common::AgentIsolation::under(storage.path()).apply(&mut command);
    command
        .arg("daemon-run")
        .env("HOME", &user)
        .env("XDG_CONFIG_HOME", user.join(".config"))
        .env("XDG_DATA_HOME", user.join(".local/share"))
        .env("PATH", path)
        .stdin(std::process::Stdio::null())
        .stdout(std::process::Stdio::null())
        .stderr(fs::File::create(storage.path().join("login-daemon.log")).unwrap());
    let mut daemon = command.spawn().unwrap();
    let daemon_pid = daemon.id();
    // Where the scenario is, for the report if it times out.
    let progress = std::sync::Mutex::new(String::new());
    let note = |text: String| *progress.lock().unwrap() = text;
    // Processes the scenario waits on, whoever their parent is by then.
    let recorded = std::sync::Mutex::new(Vec::<u32>::new());
    let deadline = Instant::now() + Duration::from_secs(30);
    let data = storage.path().join("data");
    let (metadata, endpoint) = loop {
        if let Ok(bytes) = fs::read(data.join("daemon.json"))
            && let Ok(metadata) = serde_json::from_slice::<DaemonMetadata>(&bytes)
            && let Ok(Some(endpoint)) = read_api_endpoint_from(&api_endpoint_path_in(&data))
        {
            break (metadata, endpoint);
        }
        assert!(
            daemon.try_wait().unwrap().is_none(),
            "login test daemon exited"
        );
        assert!(
            Instant::now() < deadline,
            "login test daemon failed to publish metadata"
        );
        std::thread::sleep(Duration::from_millis(10));
    };
    tokio::runtime::Runtime::new().unwrap().block_on(async {
        tokio::time::timeout(Duration::from_secs(30), async {
            let client = HttpDaemonClient::new(format!("http://{}", endpoint.address), endpoint.token).unwrap();
            // Hard-won: 9952f0845: preparation helpers in their own groups survived a closed login pane
            // The real managed Node probe owns this helper's separate group.
            // Its socket is a readiness barrier and a post-cancellation write
            // trigger: killing the group must close it without writing the file.
            let preparation = tokio::net::TcpListener::from_std(preparation).unwrap();
            {
                use tokio::io::{AsyncBufReadExt, AsyncReadExt, AsyncWriteExt};
                let terminal = client
                    .open_login_terminal("preparation".into(), 80, 24)
                    .await
                    .unwrap();
                note("the preparation login is open; waiting for its helper".into());
                eprintln!("login ending={ending}: waiting for helper readiness");
                // Hard-won: #1607: on macOS the daemon's own Node probes connected first and
                // were taken for the login's helper, which nothing then killed.
                // Their connections stay open here; the daemon stops them.
                let mut other_probes = Vec::new();
                let (mut helper, pid) = loop {
                    let (stream, _) = preparation.accept().await.unwrap();
                    let mut stream = tokio::io::BufReader::new(stream);
                    let mut line = String::new();
                    stream.read_line(&mut line).await.unwrap();
                    let (pid, owner) = line
                        .trim()
                        .split_once(' ')
                        .expect("a helper reports its pid and its owner");
                    if owner == "login" {
                        break (stream, pid.parse::<i32>().unwrap());
                    }
                    eprintln!("login ending={ending}: helper {pid} belongs to the daemon");
                    other_probes.push(stream);
                };
                recorded.lock().unwrap().push(pid.try_into().unwrap());
                note("the preparation helper is connected; ending the login".into());
                eprintln!("login ending={ending}: helper connected");
                assert_eq!(
                    unsafe { libc::getpgid(pid) },
                    pid,
                    "preparation helper needs its own group"
                );
                eprintln!("login ending={ending}: helper ready pid={pid}");
                if ending == 0 {
                    drop(terminal);
                } else if ending == 1 {
                    prepare_upgrade(&metadata).await;
                    drop(terminal);
                } else {
                    // Simulate daemon death: all duplicated masters close in
                    // the kernel. Child cleanup cannot depend on a daemon wait.
                    daemon.kill().unwrap();
                    daemon.wait().unwrap();
                    drop(terminal);
                }
                eprintln!("login ending={ending}: waiting for helper EOF");
                let mut byte = [0];
                assert_eq!(helper.read(&mut byte).await.unwrap(), 0);
                let _ = helper.get_mut().write_all(b"write").await;
                note("the preparation helper saw EOF; waiting for its group to exit".into());
                eprintln!("login ending={ending}: helper EOF received");
                // Poll rather than spin: a spinning test thread competes for CPU
                // with the very cleanup it waits for.
                while unsafe { libc::kill(-pid, 0) } == 0 {
                    tokio::time::sleep(Duration::from_millis(5)).await;
                }
                assert!(
                    !after_cancel.exists(),
                    "cancelled preparation wrote after its owner exited"
                );
                if ending > 0 {
                    return;
                }
            }
            for mode in 0..3 {
                let disconnect = mode > 0;
                if disconnect {
                    fs::write(home.join("cancel"), "").unwrap();
                }
                note(format!("fixture mode {mode}: opening the terminal"));
                let mut terminal = client
                    .open_login_terminal("fixture".into(), 80, 24)
                    .await
                    .unwrap();
                let mut transcript = Vec::new();
                loop {
                    match terminal.next_output()
                        .await
                        .unwrap()
                    {
                        TerminalOutput::Bytes(bytes) => {
                            transcript.extend(bytes);
                            let tail = &transcript[transcript.len().saturating_sub(40)..];
                            note(format!(
                                "fixture mode {mode}: waiting for the prompt; {} bytes so far, ending {:?}",
                                transcript.len(),
                                String::from_utf8_lossy(tail)
                            ));
                        }
                        other => panic!(
                            "login failed before prompt: {other:?}; {}",
                            String::from_utf8_lossy(&transcript)
                        ),
                    }
                    if transcript.ends_with(if disconnect { b"waiting" } else { b"Code: " }) {
                        break;
                    }
                }
                if disconnect {
                    note(format!("fixture mode {mode}: prompt seen; reading the harness child's pid"));
                    let child: i32 = fs::read_to_string(home.join("child"))
                        .unwrap()
                        .parse()
                        .unwrap();
                    recorded.lock().unwrap().push(child.try_into().unwrap());
                    if mode == 1 {
                        // Fill the PTY input while the harness is not reading;
                        // disconnect must still reach the process-group owner.
                        note(format!("fixture mode {mode}: sending 128 KiB of input the harness does not read"));
                        terminal.send_input(TerminalInput::Bytes(vec![b'x'; 131072]))
                        .await
                        .unwrap();
                    }
                    if mode == 2 {
                        note(format!("fixture mode {mode}: preparing the daemon upgrade"));
                        prepare_upgrade(&metadata).await;
                        note(format!("fixture mode {mode}: upgrade prepared; waiting for the terminal to end"));
                        loop {
                            match terminal.next_output().await {
                                Ok(TerminalOutput::Failed(message)) => {
                                    assert!(message.contains("retry Login"));
                                    break;
                                }
                                Ok(TerminalOutput::Bytes(_)) => {}
                                // The daemon aborts disposable connection tasks on
                                // handoff. The pane renders EOF as a retry notice.
                                Err(error) => {
                                    assert!(error.is::<mj_client::daemon::DaemonTransportLost>(), "{error:#}");
                                    break;
                                }
                                other => panic!("handoff did not end terminal: {other:?}"),
                            }
                        }
                    }
                    let input = terminal.input();
                    drop(terminal);
                    note(format!("fixture mode {mode}: terminal dropped; waiting for harness child {child} to die"));
                    loop {
                        #[cfg(target_os = "linux")]
                        let alive = fs::read_to_string(format!("/proc/{child}/stat"))
                            .is_ok_and(|state| state.split_whitespace().nth(2) != Some("Z"));
                        #[cfg(not(target_os = "linux"))]
                        let alive = unsafe { libc::kill(child, 0) == 0 };
                        if !alive {
                            break;
                        }
                        tokio::time::sleep(Duration::from_millis(10)).await;
                    }
                    if mode == 1 {
                        note(format!("fixture mode {mode}: child gone; checking the closed terminal refuses input"));
                        let error = input.send_input(TerminalInput::Bytes(vec![b'x'])).await.unwrap_err();
                        assert_eq!(error.downcast::<HttpApiError>().unwrap().status, 404);
                    }
                } else {
                    assert!(transcript.len() > 131072);
                    note(format!("fixture mode {mode}: prompt seen; sending the resize and the code"));
                    terminal.send_input(TerminalInput::Resize {
                            cols: 100,
                            rows: 40,
                        })
                    .await
                    .unwrap();
                    terminal.send_input(TerminalInput::Bytes(b"daemon-code\n".to_vec()))
                    .await
                    .unwrap();
                    note(format!("fixture mode {mode}: code sent; waiting for the login to exit"));
                    loop {
                        match terminal.next_output()
                            .await
                            .unwrap()
                        {
                            TerminalOutput::Bytes(bytes) => transcript.extend(bytes),
                            TerminalOutput::Exited { code } => {
                                assert_eq!(code, 0, "{}", String::from_utf8_lossy(&transcript));
                                break;
                            }
                            TerminalOutput::Failed(error) => panic!("{error}"),
                        }
                    }
                    assert_eq!(
                        fs::read_to_string(home.join("credential")).unwrap(),
                        "daemon-code"
                    );
                    assert_eq!(
                        fs::read_to_string(home.join("size")).unwrap().trim(),
                        "40 100"
                    );
                    assert!(String::from_utf8_lossy(&transcript).contains("saved"));
                }
            }
        })
        .await
        .unwrap_or_else(|_| {
            // Say which helpers ran and what is still alive: a helper that
            // outlives its login is the failure this test exists to catch.
            // Everything under the daemon, with what each process waits on:
            // the stalled one is the login's harness or a helper, and a
            // process listing by name would miss the harness.
            let ps = Command::new("ps")
                .args(["-axo", "pid=,ppid=,pgid=,stat=,wchan=,command="])
                .output();
            let (listing, ps_problem) = match &ps {
                Ok(output) => (
                    String::from_utf8_lossy(&output.stdout).into_owned(),
                    // A ps that rejects a column says so here; the listing
                    // alone would not show that it is incomplete.
                    String::from_utf8_lossy(&output.stderr).trim().to_owned(),
                ),
                Err(error) => (String::new(), format!("could not run ps: {error}")),
            };
            let rows: Vec<(u32, u32, u32, &str)> = listing
                .lines()
                .filter_map(|line| {
                    let mut fields = line.split_whitespace();
                    let pid = fields.next()?.parse().ok()?;
                    let parent = fields.next()?.parse().ok()?;
                    let group = fields.next()?.parse().ok()?;
                    Some((pid, parent, group, line))
                })
                .collect();
            let mut family = vec![daemon_pid];
            let mut processes = Vec::new();
            let mut next = 0;
            while next < family.len() {
                let owner = family[next];
                next += 1;
                for (pid, parent, _, line) in &rows {
                    if *parent == owner {
                        family.push(*pid);
                        processes.push(*line);
                    }
                }
            }
            // A process whose parent already exited belongs to no family, so
            // look up the ones the scenario recorded, and their groups, directly.
            let recorded = recorded.lock().unwrap();
            processes.extend(
                rows.iter()
                    .filter(|(pid, _, group, _)| {
                        !family.contains(pid)
                            && (recorded.contains(pid) || recorded.contains(group))
                    })
                    .map(|(_, _, _, line)| *line),
            );
            let processes = processes.join("\n");
            panic!(
                "daemon login integration timed out in ending {ending} while: {}\nhelpers started:\n{}\nprocesses under the daemon (pid ppid pgid stat wchan command):\n{processes}\nps stderr: {ps_problem}",
                progress.lock().unwrap(),
                fs::read_to_string(&helper_trace).unwrap_or_default()
            )
        });
    });
    daemon.wait().unwrap();
}

#[test]
fn force_stop_clears_only_the_unreachable_legacy_container_record() {
    use mj_client::daemon::{
        ApiEndpointMetadata, DaemonMetadata, DaemonPlacement, PROTOCOL_VERSION,
        api_endpoint_path_in, write_api_endpoint_to,
    };

    let storage = upgrade_storage();
    let data = storage.path().join("data");
    fs::create_dir_all(&data).unwrap();
    let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    let metadata = DaemonMetadata {
        protocol_version: PROTOCOL_VERSION,
        pid: 0,
        address: listener.local_addr().unwrap(),
        token: "legacy-container-fixture".into(),
        started_at: "2026-11-23T00:00:00Z".into(),
        build_version: env!("CARGO_PKG_VERSION").into(),
        instance_id: String::new(),
        placement: DaemonPlacement::Host,
    };
    drop(listener);
    let path = data.join("daemon.json");
    fs::write(&path, serde_json::to_vec(&metadata).unwrap()).unwrap();
    let api_path = api_endpoint_path_in(&data);
    write_api_endpoint_to(
        &api_path,
        &ApiEndpointMetadata {
            address: metadata.address,
            token: "stale-http".into(),
            pid: 0,
            instance_id: "stopped".into(),
            protocol_version: PROTOCOL_VERSION,
        },
    )
    .unwrap();
    let output = mj_core::subprocess::run_with_input(
        upgrade_command(&storage).args(["daemon", "stop"]),
        &[],
    )
    .unwrap();
    assert!(!output.status.success());
    let stderr = String::from_utf8_lossy(&output.stderr);
    assert!(stderr.contains("mj daemon stop --force"), "{stderr}");
    assert!(path.is_file());
    assert!(api_path.is_file());

    let output = mj_core::subprocess::run_with_input(
        upgrade_command(&storage).args(["daemon", "stop", "--force"]),
        &[],
    )
    .unwrap();
    let stderr = String::from_utf8_lossy(&output.stderr);
    assert!(output.status.success(), "{stderr}");
    assert!(
        stderr.contains("Cleared the stale container daemon record"),
        "{stderr}"
    );
    assert!(!path.exists());
    assert!(!api_path.exists());
    assert!(!data.join("daemon-container.json").exists());
}

/// An `mj` for the store at `data`/`config` with no `--instance`, so the store
/// seeds its own random ownership identity the way a default install does.
#[cfg(unix)]
fn fence_command(
    storage: &common::DaemonStorage,
    data: &std::path::Path,
    config: &std::path::Path,
) -> Command {
    let mut command = Command::new(env!("CARGO_BIN_EXE_mj"));
    common::own_test_daemons(&mut command)
        .env("MJ_DATA_DIR", data)
        .env("MJ_CONFIG_DIR", config)
        .env("MJOLNIR_NO_UPDATE_CHECK", "1")
        .env("XDG_RUNTIME_DIR", storage.path());
    common::AgentIsolation::under(storage.path()).apply(&mut command);
    // `AgentIsolation` points the XDG directories at the shared fixture root;
    // this test's stores are the explicit directories above.
    command
}

#[cfg(unix)]
fn run_fence_command(
    storage: &common::DaemonStorage,
    data: &std::path::Path,
    config: &std::path::Path,
    args: &[&str],
) -> (bool, String) {
    let log = storage.path().join(format!(
        "fence-{}-{}.log",
        args.join("-").replace(['/', ':'], "_"),
        data.file_name().unwrap().to_string_lossy()
    ));
    let (status, output) =
        run_client_with_deadline(fence_command(storage, data, config).args(args), &log);
    (status.success(), output)
}

#[cfg(unix)]
fn copy_directory(from: &std::path::Path, to: &std::path::Path) {
    fs::create_dir_all(to).unwrap();
    for entry in fs::read_dir(from).unwrap() {
        let entry = entry.unwrap();
        let target = to.join(entry.file_name());
        let kind = entry.file_type().unwrap();
        if kind.is_dir() {
            copy_directory(&entry.path(), &target);
        } else if kind.is_file() {
            fs::copy(entry.path(), target).unwrap();
        }
    }
}

#[cfg(unix)]
fn stored_daemon_pid(data: &std::path::Path) -> u32 {
    let metadata: mj_client::daemon::DaemonMetadata =
        serde_json::from_slice(&fs::read(data.join("daemon.json")).unwrap()).unwrap();
    metadata.pid
}

/// `mj daemon fence` stops a running daemon and leaves the store refusing
/// every daemon, whether started by a client or by `daemon-run`; the refusal
/// travels with a copy of the data directory, worded for a copy; `unfence`
/// restores startup; and the copy keeps the ownership identity.
#[cfg(unix)]
#[test]
fn daemon_fence_stops_the_daemon_refuses_clients_and_follows_a_copy() {
    let storage = upgrade_storage();
    let data = storage.path().join("data");
    let config = storage.path().join("config");

    let (ok, output) =
        run_fence_command(&storage, &data, &config, &["daemon", "endpoint", "--json"]);
    assert!(ok, "{output}");
    let pid = stored_daemon_pid(&data);
    assert!(common::process_exists(pid));
    let identity = fs::read(data.join("instance-identity")).unwrap();
    assert_eq!(identity.len(), 16, "a new store gets a random identity");

    let (ok, output) = run_fence_command(
        &storage,
        &data,
        &config,
        &["daemon", "fence", "--to", "ssh://b", "--note", "test"],
    );
    assert!(ok, "{output}");
    assert!(output.contains("Fenced the store"), "{output}");
    assert!(
        !common::process_exists(pid),
        "fence left the daemon running"
    );

    // A client is refused before it spawns a daemon.
    let (ok, output) =
        run_fence_command(&storage, &data, &config, &["daemon", "endpoint", "--json"]);
    assert!(!ok, "{output}");
    assert!(output.contains("was moved to ssh://b"), "{output}");
    assert!(output.contains("Note: test"), "{output}");
    assert!(
        output.contains("Do not run `mj daemon unfence`"),
        "{output}"
    );
    assert!(!data.join("daemon.json").exists(), "a daemon was started");

    let (ok, output) = run_fence_command(&storage, &data, &config, &["daemon", "status"]);
    assert!(ok, "{output}");
    assert!(output.contains("daemon is stopped"), "{output}");
    assert!(output.contains("The store is fenced"), "{output}");

    // A copy refuses too, in the words for a copy, and keeps the identity.
    let copy_data = storage.path().join("copy-data");
    let copy_config = storage.path().join("copy-config");
    copy_directory(&data, &copy_data);
    copy_directory(&config, &copy_config);
    let (ok, output) = run_fence_command(
        &storage,
        &copy_data,
        &copy_config,
        &["daemon", "endpoint", "--json"],
    );
    assert!(!ok, "{output}");
    assert!(output.contains("is a copy fenced on"), "{output}");
    assert!(output.contains("mj daemon unfence"), "{output}");
    assert!(!copy_data.join("daemon.json").exists());

    let (ok, output) =
        run_fence_command(&storage, &copy_data, &copy_config, &["daemon", "unfence"]);
    assert!(ok, "{output}");
    let (ok, output) = run_fence_command(
        &storage,
        &copy_data,
        &copy_config,
        &["daemon", "endpoint", "--json"],
    );
    assert!(ok, "{output}");
    assert_eq!(
        fs::read(copy_data.join("instance-identity")).unwrap(),
        identity,
        "the copy runs under the original's ownership identity"
    );
    let (ok, output) = run_fence_command(&storage, &copy_data, &copy_config, &["daemon", "stop"]);
    assert!(ok, "{output}");

    // The original is still fenced until it is unfenced there.
    let (ok, output) = run_fence_command(&storage, &data, &config, &["daemon", "unfence"]);
    assert!(ok, "{output}");
    assert!(output.contains("Removed the fence"), "{output}");
    let (ok, output) =
        run_fence_command(&storage, &data, &config, &["daemon", "endpoint", "--json"]);
    assert!(ok, "{output}");
    let (ok, output) = run_fence_command(&storage, &data, &config, &["daemon", "stop"]);
    assert!(ok, "{output}");
}

/// A client that waits on `daemon-start.lock` while a fence is being written
/// reads the fence after it gets the lock and refuses, instead of spawning a
/// daemon on the store the fence just closed.
#[cfg(unix)]
#[test]
fn a_client_waiting_on_the_start_lock_sees_the_fence_instead_of_spawning() {
    let storage = upgrade_storage();
    let data = storage.path().join("data");
    let config = storage.path().join("config");

    // Create the store and its fence table, then leave it unfenced.
    for args in [
        &["daemon", "fence", "--to", "ssh://b"][..],
        &["daemon", "unfence"][..],
    ] {
        let (ok, output) = run_fence_command(&storage, &data, &config, args);
        assert!(ok, "{output}");
    }

    let lock_path = data.join("daemon-start.lock");
    let lock = fs::OpenOptions::new().write(true).open(&lock_path).unwrap();
    lock.lock().unwrap();

    let log = storage.path().join("waiting-client.log");
    let output = fs::File::create(&log).unwrap();
    let mut waiting = fence_command(&storage, &data, &config)
        .args(["daemon", "endpoint", "--json"])
        .stdin(std::process::Stdio::null())
        .stdout(output.try_clone().unwrap())
        .stderr(output)
        .spawn()
        .unwrap();
    std::thread::sleep(std::time::Duration::from_secs(2));
    assert!(
        waiting.try_wait().unwrap().is_none(),
        "the client did not wait for the start lock: {}",
        fs::read_to_string(&log).unwrap_or_default()
    );

    // The fence lands while the client is waiting.
    let store = rusqlite::Connection::open(data.join("mj.sqlite3")).unwrap();
    store
        .execute(
            "INSERT INTO store_fence
                 (singleton, destination, fenced_at, fenced_host, fenced_data_dir, note)
             VALUES (1, 'ssh://b', '2026-11-25T00:00:00Z', ?1, ?2, NULL)",
            rusqlite::params![
                mj_core::storage::local_host_name(),
                std::os::unix::ffi::OsStrExt::as_bytes(data.as_os_str()),
            ],
        )
        .unwrap();
    drop(store);
    lock.unlock().unwrap();

    let status = waiting.wait().unwrap();
    let output = fs::read_to_string(&log).unwrap_or_default();
    assert!(!status.success(), "{output}");
    assert!(output.contains("was moved to ssh://b"), "{output}");
    assert!(!data.join("daemon.json").exists(), "a daemon was started");
}
