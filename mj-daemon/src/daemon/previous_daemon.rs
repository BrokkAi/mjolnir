use super::*;
use mj_core::daemon_exit::{
    DaemonExitRecord, DaemonLaunch, daemon_exits_dir, format_exit_reason, read_daemon_exit_record,
};
use std::collections::HashSet;
use std::ffi::OsString;

/// Why the previous daemon of this instance is gone, judged from what it left
/// behind. A daemon removes `daemon.json` on every exit path it controls (the
/// epilogue and the shutdown watchdog), so a record that is still there once
/// this daemon owns the store means the previous one did not shut down.
const HOST_RESTARTED: &str = "the host restarted after the previous daemon was last seen";
const STOPPED_UNCLEANLY: &str = "the previous daemon stopped without a clean shutdown";

fn conclusion(last_seen: Option<SystemTime>, boot: Option<SystemTime>) -> &'static str {
    match (last_seen, boot) {
        (Some(last_seen), Some(boot)) if boot > last_seen => HOST_RESTARTED,
        _ => STOPPED_UNCLEANLY,
    }
}

/// The host's boot time. Only Linux exposes it cheaply (`btime` in
/// `/proc/stat`); elsewhere the field is left out.
fn host_boot_time() -> Option<SystemTime> {
    #[cfg(target_os = "linux")]
    {
        let stat = fs::read_to_string("/proc/stat").ok()?;
        let seconds = stat
            .lines()
            .find_map(|line| line.strip_prefix("btime "))?
            .trim()
            .parse::<u64>()
            .ok()?;
        Some(UNIX_EPOCH + Duration::from_secs(seconds))
    }
    #[cfg(not(target_os = "linux"))]
    {
        None
    }
}

/// The daemon-kind logs in the log directory, with their parsed names. The
/// file name format is owned by `mj_core::logging`.
fn daemon_logs(data_dir: &Path) -> Vec<(PathBuf, mj_core::logging::DaemonLogName)> {
    fs::read_dir(mj_core::config::DataLayout::at(data_dir).logs_dir())
        .into_iter()
        .flatten()
        .filter_map(Result::ok)
        .filter_map(|entry| {
            let parsed = mj_core::logging::parse_daemon_log_name(entry.file_name().to_str()?)?;
            Some((entry.path(), parsed))
        })
        .collect()
}

/// When the daemon with `pid` last wrote its tracing log, which the daemon
/// already keeps current: the cheapest record of when it was last alive.
fn selected_logs(
    data_dir: &Path,
    pid: u32,
    name: Option<Option<&str>>,
    claimed: &HashSet<OsString>,
) -> Vec<PathBuf> {
    match name {
        Some(name) => name
            .and_then(|name| mj_client::logging::named_daemon_log(data_dir, name))
            .into_iter()
            .collect(),
        None => daemon_logs(data_dir)
            .into_iter()
            .filter(|(path, parsed)| {
                parsed.pid == Some(pid)
                    && !parsed.crashed
                    && path.file_name().is_none_or(|name| !claimed.contains(name))
            })
            .map(|(path, _)| path)
            .collect(),
    }
}

fn last_logged_at(paths: &[PathBuf]) -> Option<SystemTime> {
    paths
        .iter()
        .filter_map(|path| path.metadata().ok()?.modified().ok())
        .max()
}

/// Rename the previous daemon's tracing log to its crashed name so log
/// retention keeps it apart from ordinary logs. An identified launch's
/// archived name carries its launch ID where a PID would otherwise let a later
/// launch claim it by reusing that PID. Returns the new paths.
fn keep_crashed_logs(paths: &[PathBuf], launch_id: Option<&str>) -> Vec<PathBuf> {
    let mut kept = Vec::new();
    for path in paths {
        let Some(crashed) = path
            .file_name()
            .and_then(|file| file.to_str())
            .and_then(|file| mj_core::logging::crashed_daemon_log_name(file, launch_id))
        else {
            continue;
        };
        let destination = path.with_file_name(crashed);
        match fs::rename(path, &destination) {
            Ok(()) => kept.push(destination),
            Err(error) => tracing::warn!(
                log = %path.display(),
                %error,
                "could not keep the crashed daemon's log under its crashed name"
            ),
        }
    }
    kept
}

fn rfc3339(time: SystemTime) -> String {
    chrono::DateTime::<chrono::Utc>::from(time).to_rfc3339_opts(chrono::SecondsFormat::Secs, true)
}

/// Report abnormal exits and preserve their diagnostic logs. Call this only
/// while holding the controller store guard, which excludes a live predecessor.
pub(super) fn report_unclean_previous_daemon(previous_launch: Option<&DaemonLaunch>) {
    report_unclean_previous_daemon_at(
        mj_core::config::DataLayout::current().root(),
        read_metadata_any(),
        previous_launch,
        host_boot_time,
    );
}

fn report_unclean_previous_daemon_at(
    data_dir: &Path,
    previous: Result<DaemonMetadata>,
    previous_launch: Option<&DaemonLaunch>,
    host_boot_time: impl FnOnce() -> Option<SystemTime>,
) {
    let mut exits = read_exit_records(data_dir);
    let claimed: HashSet<OsString> = exits
        .iter()
        .filter_map(|(_, record)| record.log_file.as_ref())
        .chain(previous_launch.and_then(|launch| launch.log_file.as_ref()))
        .map(OsString::from)
        .collect();
    match previous {
        Ok(previous) if previous.pid > 0 => {
            let boot = host_boot_time();
            let previous_id = previous_launch
                .filter(|launch| launch.pid == previous.pid)
                .map(|launch| launch.launch_id.as_str());
            if let Some(index) = exits.iter().position(|(_, record)| {
                match (previous_id, record.launch_id.as_deref()) {
                    (Some(expected), Some(actual)) => expected == actual,
                    (None, None) => record.pid == previous.pid,
                    (Some(_), None) => false,
                    (None, Some(_)) => false,
                }
            }) {
                let (path, record) = exits.remove(index);
                let matched_launch = previous_launch.filter(|launch| {
                    Some(launch.launch_id.as_str()) == record.launch_id.as_deref()
                });
                report_exit_record(
                    data_dir,
                    &record,
                    Some((&previous, boot)),
                    matched_launch,
                    &claimed,
                );
                remove_exit_record(&path);
            } else {
                let name = previous_launch
                    .filter(|launch| launch.pid == previous.pid)
                    .and_then(|launch| launch.log_file.as_deref())
                    .map(Some);
                let paths = selected_logs(data_dir, previous.pid, name, &claimed);
                let last_seen = last_logged_at(&paths);
                let kept_logs = keep_crashed_logs(&paths, previous_id);
                tracing::warn!(
                    previous_pid = previous.pid,
                    launch_id = previous_id,
                    previous_started_at = %previous.started_at,
                    last_seen = %timestamp(last_seen),
                    host_boot = %boot_timestamp(boot),
                    kept_logs = ?kept_logs,
                    "{}",
                    conclusion(last_seen, boot)
                );
            }
        }
        Err(error) if daemon_not_running(&error).is_none() => {
            tracing::warn!(
                error = %format!("{error:#}"),
                "the previous daemon left a daemon.json that could not be read; it did not shut down cleanly"
            );
        }
        // A host-side container record has PID 0. It does not identify
        // a process in this namespace.
        _ => {}
    }

    for (path, record) in exits {
        let matched_launch = previous_launch
            .filter(|launch| Some(launch.launch_id.as_str()) == record.launch_id.as_deref());
        report_exit_record(data_dir, &record, None, matched_launch, &claimed);
        remove_exit_record(&path);
    }
}

fn timestamp(time: Option<SystemTime>) -> String {
    time.map_or_else(|| "unknown".to_owned(), rfc3339)
}

fn boot_timestamp(time: Option<SystemTime>) -> String {
    time.map_or_else(|| "not available".to_owned(), rfc3339)
}

fn read_exit_records(data_dir: &Path) -> Vec<(PathBuf, DaemonExitRecord)> {
    let directory = daemon_exits_dir(data_dir);
    let entries = match fs::read_dir(&directory) {
        Ok(entries) => entries,
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => return Vec::new(),
        Err(error) => {
            tracing::warn!(directory = %directory.display(), %error, "could not list daemon exit records");
            return Vec::new();
        }
    };

    let mut paths = Vec::new();
    for entry in entries {
        let path = match entry {
            Ok(entry) => entry.path(),
            Err(error) => {
                tracing::warn!(directory = %directory.display(), %error, "could not read a daemon exit directory entry");
                continue;
            }
        };
        if path.extension().is_none_or(|extension| extension != "json")
            || path
                .file_name()
                .is_some_and(|name| name.as_encoded_bytes().starts_with(b"."))
        {
            continue;
        }
        match path.symlink_metadata() {
            Ok(metadata) if metadata.is_file() => paths.push(path),
            Ok(_) => {}
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => {}
            Err(error) => {
                tracing::warn!(path = %path.display(), %error, "could not inspect daemon exit record");
            }
        }
    }
    paths.sort();

    paths
        .into_iter()
        .filter_map(|path| match read_daemon_exit_record(&path) {
            Ok(record) => Some((path, record)),
            Err(error) => {
                tracing::warn!(path = %path.display(), error = %format!("{error:#}"), "could not read daemon exit record");
                remove_exit_record(&path);
                None
            }
        })
        .collect()
}

fn report_exit_record(
    data_dir: &Path,
    record: &DaemonExitRecord,
    previous: Option<(&DaemonMetadata, Option<SystemTime>)>,
    matched_launch: Option<&DaemonLaunch>,
    claimed: &HashSet<OsString>,
) {
    let previous_pid = previous.map_or(record.pid, |(metadata, _)| metadata.pid);
    let name = if let Some(file) = record.log_file.as_deref() {
        Some(Some(file))
    } else {
        record
            .launch_id
            .as_ref()
            .map(|_| matched_launch.and_then(|launch| launch.log_file.as_deref()))
    };
    let paths = selected_logs(data_dir, previous_pid, name, claimed);
    let last_seen = last_logged_at(&paths);
    let kept_logs = keep_crashed_logs(&paths, record.launch_id.as_deref());
    tracing::warn!(
        previous_pid,
        launch_id = record.launch_id.as_deref(),
        previous_started_at = previous.map(|(metadata, _)| metadata.started_at.as_str()),
        exited_at = %record.exited_at,
        exit_code = record.exit_code,
        signal = record.signal,
        signal_name = record.signal_name.as_deref(),
        core_dumped = record.core_dumped,
        last_seen = %timestamp(last_seen),
        host_boot = previous.map(|(_, boot)| boot_timestamp(boot)).as_deref(),
        kept_logs = ?kept_logs,
        "{}",
        format_exit_reason(record)
    );
}

fn remove_exit_record(path: &Path) {
    if let Err(error) = fs::remove_file(path)
        && error.kind() != std::io::ErrorKind::NotFound
    {
        tracing::warn!(path = %path.display(), %error, "could not remove daemon exit record");
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn previous(pid: u32) -> DaemonMetadata {
        DaemonMetadata {
            pid,
            protocol_version: PROTOCOL_VERSION,
            address: "127.0.0.1:1".parse().unwrap(),
            token: "fixture".to_owned(),
            started_at: "2026-11-06T16:35:01Z".to_owned(),
            build_version: "fixture".to_owned(),
            instance_id: String::new(),
            placement: DaemonPlacement::Host,
        }
    }

    fn absent(data_dir: &Path) -> Result<DaemonMetadata> {
        Err(DaemonNotRunning {
            metadata_path: data_dir.join("daemon.json"),
        }
        .into())
    }

    fn report(
        data_dir: &Path,
        metadata: Result<DaemonMetadata>,
        boot: Option<SystemTime>,
    ) -> String {
        let trace = tempfile::NamedTempFile::new().unwrap();
        let subscriber = tracing_subscriber::fmt()
            .without_time()
            .with_ansi(false)
            .with_writer(trace.reopen().unwrap())
            .finish();
        tracing::subscriber::with_default(subscriber, || {
            report_unclean_previous_daemon_at(data_dir, metadata, None, || boot);
        });
        fs::read_to_string(trace.path()).unwrap()
    }

    fn daemon_log(data_dir: &Path, pid: u32) -> PathBuf {
        let logs = data_dir.join("logs");
        fs::create_dir_all(&logs).unwrap();
        let path = logs.join(format!("mj-daemon-20261106T163501.626Z-{pid}.log"));
        fs::write(&path, "log").unwrap();
        path
    }

    fn exit_record(data_dir: &Path, pid: u32) -> PathBuf {
        use mj_core::daemon_exit::{DAEMON_EXIT_SCHEMA, write_daemon_exit_record};

        write_daemon_exit_record(
            &daemon_exits_dir(data_dir),
            &DaemonExitRecord {
                schema: DAEMON_EXIT_SCHEMA,
                pid,
                waiter_pid: Some(pid - 1),
                launch_id: None,
                log_file: None,
                exited_at: "2026-11-06T16:35:02Z".to_owned(),
                exit_code: None,
                signal: Some(9),
                signal_name: Some("SIGKILL".to_owned()),
                core_dumped: Some(false),
            },
        )
        .unwrap()
    }

    #[test]
    fn legacy_exit_with_named_log_preserves_only_its_own_log() {
        use mj_core::daemon_exit::{DAEMON_EXIT_SCHEMA, write_daemon_exit_record};
        let directory = tempfile::tempdir().unwrap();
        let root = directory.path();
        let logs = root.join("logs");
        fs::create_dir(&logs).unwrap();
        let actual = logs.join("mj-daemon-20261106T163501.626Z-42.log");
        let other = logs.join("mj-daemon-20261106T163502.626Z-42.log");
        for (path, seconds) in [(&actual, 1_000), (&other, 2_000)] {
            let file = fs::File::create(path).unwrap();
            file.set_modified(UNIX_EPOCH + Duration::from_secs(seconds))
                .unwrap();
        }
        let record = DaemonExitRecord {
            schema: DAEMON_EXIT_SCHEMA,
            pid: 42,
            waiter_pid: Some(41),
            launch_id: None,
            log_file: Some(actual.file_name().unwrap().to_str().unwrap().to_owned()),
            exited_at: String::new(),
            exit_code: Some(1),
            signal: None,
            signal_name: None,
            core_dumped: None,
        };
        write_daemon_exit_record(&daemon_exits_dir(root), &record).unwrap();
        let warnings = report(root, absent(root), None);
        assert!(warnings.contains("1970-01-01T00:16:40Z"), "{warnings}");
        assert!(warnings.contains("163501.626Z"), "{warnings}");
        assert!(!warnings.contains("163502.626Z"), "{warnings}");
        assert!(actual.with_extension("crashed.log").is_file());
        assert!(other.is_file());
    }

    #[test]
    fn reused_pid_crashes_keep_only_their_launch_logs_and_timestamps() {
        use mj_core::daemon_exit::{DAEMON_EXIT_SCHEMA, write_daemon_exit_record};
        let directory = tempfile::tempdir().unwrap();
        let root = directory.path();
        let logs = root.join("logs");
        fs::create_dir(&logs).unwrap();
        let first = "mj-daemon-20261106T163501.626Z-42.log";
        let second = "mj-daemon-20261106T163502.626Z-42.log";
        for (name, seconds) in [(first, 1_000), (second, 2_000)] {
            let file = fs::File::create(logs.join(name)).unwrap();
            file.set_modified(UNIX_EPOCH + Duration::from_secs(seconds))
                .unwrap();
        }
        for (id, name) in [('a', Some(first)), ('b', Some(second)), ('0', None)] {
            write_daemon_exit_record(
                &daemon_exits_dir(root),
                &DaemonExitRecord {
                    schema: DAEMON_EXIT_SCHEMA,
                    pid: 42,
                    waiter_pid: None,
                    launch_id: Some(id.to_string().repeat(64)),
                    log_file: name.map(str::to_owned),
                    exited_at: String::new(),
                    exit_code: Some(1),
                    signal: None,
                    signal_name: None,
                    core_dumped: None,
                },
            )
            .unwrap();
        }
        // The legacy record must not take a log reserved by an identified launch.
        exit_record(root, 42);
        let warnings = report(root, absent(root), None);
        let line = |c: char| {
            warnings
                .lines()
                .find(|line| line.contains(&c.to_string().repeat(64)))
                .unwrap()
        };
        let one = line('a');
        let two = line('b');
        let none = line('0');
        assert!(
            one.contains("1970-01-01T00:16:40Z") && one.contains("163501.626Z"),
            "{warnings}"
        );
        assert!(!one.contains("163502.626Z"), "{warnings}");
        assert!(
            two.contains("1970-01-01T00:33:20Z") && two.contains("163502.626Z"),
            "{warnings}"
        );
        assert!(
            none.contains("last_seen=unknown") && none.contains("kept_logs=[]"),
            "{warnings}"
        );
        let archived = |name: &str, id: char| {
            mj_core::logging::crashed_daemon_log_name(name, Some(&id.to_string().repeat(64)))
                .unwrap()
        };
        assert!(logs.join(archived(first, 'a')).is_file());
        assert!(logs.join(archived(second, 'b')).is_file());
        assert!(!logs.join(first).exists());
        assert!(!logs.join(second).exists());
    }

    #[test]
    fn previous_sidecar_without_exit_record_preserves_only_its_named_log() {
        let directory = tempfile::tempdir().unwrap();
        let root = directory.path();
        let first = daemon_log(root, 42);
        let other = root.join("logs/mj-daemon-20261106T163502.626Z-42.log");
        fs::write(&other, "other").unwrap();
        let launch = DaemonLaunch {
            pid: 42,
            launch_id: "a".repeat(64),
            log_file: Some(first.file_name().unwrap().to_str().unwrap().to_owned()),
        };
        report_unclean_previous_daemon_at(root, Ok(previous(42)), Some(&launch), || None);
        let archived = mj_core::logging::crashed_daemon_log_name(
            first.file_name().unwrap().to_str().unwrap(),
            Some(&launch.launch_id),
        )
        .unwrap();
        assert!(first.with_file_name(archived).is_file());
        assert!(!first.exists());
        assert!(other.is_file());
    }

    #[test]
    fn previous_daemon_exit_record_and_metadata_are_reported_together() {
        let directory = tempfile::tempdir().unwrap();
        let data_dir = directory.path();
        let pid = 42;
        let log = daemon_log(data_dir, pid);
        let exit = exit_record(data_dir, pid);
        let boot = Some(UNIX_EPOCH + Duration::from_secs(1_300));

        let warnings = report(data_dir, Ok(previous(pid)), boot);
        assert_eq!(warnings.lines().count(), 1, "{warnings}");
        for field in [
            "WARN",
            "terminated by signal SIGKILL (9)",
            "previous_pid=42",
            "previous_started_at=\"2026-11-06T16:35:01Z\"",
            "exited_at=2026-11-06T16:35:02Z",
            "signal=9",
            "signal_name=\"SIGKILL\"",
            "core_dumped=false",
            "last_seen=",
            "host_boot=\"1970-01-01T00:21:40Z\"",
            "kept_logs=",
        ] {
            assert!(warnings.contains(field), "missing {field}: {warnings}");
        }
        assert!(!log.exists());
        assert!(log.with_extension("crashed.log").exists());
        assert!(!exit.exists());
        // This daemon publishes and later removes its own metadata.
        assert!(report(data_dir, absent(data_dir), boot).is_empty());
    }

    #[test]
    fn previous_daemon_matches_its_launch_and_reports_other_launches_separately() {
        use mj_core::daemon_exit::{DAEMON_EXIT_SCHEMA, write_daemon_exit_record};

        let directory = tempfile::tempdir().unwrap();
        let data_dir = directory.path();
        let own = "a".repeat(64);
        let other = "b".repeat(64);
        let previous_launch = DaemonLaunch {
            pid: 42,
            launch_id: own.clone(),
            log_file: None,
        };
        // A legacy record may reuse this daemon's PID.
        exit_record(data_dir, 42);
        // The waiter may have reaped a scope launcher with a different PID.
        for (pid, id) in [(41, &own), (42, &other)] {
            write_daemon_exit_record(
                &daemon_exits_dir(data_dir),
                &DaemonExitRecord {
                    schema: DAEMON_EXIT_SCHEMA,
                    pid,
                    waiter_pid: None,
                    launch_id: Some(id.clone()),
                    log_file: None,
                    exited_at: "2026-11-06T16:35:02Z".into(),
                    exit_code: Some(1),
                    signal: None,
                    signal_name: None,
                    core_dumped: None,
                },
            )
            .unwrap();
        }
        let trace = tempfile::NamedTempFile::new().unwrap();
        let subscriber = tracing_subscriber::fmt()
            .without_time()
            .with_ansi(false)
            .with_writer(trace.reopen().unwrap())
            .finish();
        tracing::subscriber::with_default(subscriber, || {
            report_unclean_previous_daemon_at(
                data_dir,
                Ok(previous(42)),
                Some(&previous_launch),
                || None,
            );
        });
        let warnings = fs::read_to_string(trace.path()).unwrap();
        let own_line = warnings.lines().find(|line| line.contains(&own)).unwrap();
        let other_line = warnings.lines().find(|line| line.contains(&other)).unwrap();
        assert!(
            own_line.contains("previous_started_at=\"2026-11-06T16:35:01Z\""),
            "{warnings}"
        );
        assert!(!other_line.contains("previous_started_at"), "{warnings}");
        assert_eq!(warnings.lines().count(), 3, "{warnings}");
        let legacy_line = warnings
            .lines()
            .find(|line| line.contains("signal=9"))
            .unwrap();
        assert!(!legacy_line.contains("previous_started_at"), "{warnings}");
    }

    #[test]
    fn previous_daemon_exit_records_survive_absent_container_or_unreadable_metadata() {
        let directory = tempfile::tempdir().unwrap();
        let data_dir = directory.path();
        for (pid, metadata) in [
            (42, absent(data_dir)),
            (43, Ok(previous(0))),
            (44, Err(anyhow!("invalid metadata fixture"))),
        ] {
            let log = daemon_log(data_dir, pid);
            let exit = exit_record(data_dir, pid);
            let warnings = report(data_dir, metadata, None);
            assert!(warnings.contains("WARN"), "{warnings}");
            assert!(
                warnings.contains(&format!("previous_pid={pid}")),
                "{warnings}"
            );
            assert!(
                warnings.contains("terminated by signal SIGKILL (9)"),
                "{warnings}"
            );
            assert!(warnings.contains("signal=9"), "{warnings}");
            assert!(!warnings.contains("previous_started_at"), "{warnings}");
            assert!(!log.exists());
            assert!(log.with_extension("crashed.log").exists());
            assert!(!exit.exists());
        }
        assert!(report(data_dir, absent(data_dir), None).is_empty());
    }

    #[test]
    fn previous_daemon_without_exit_record_still_infers_a_host_restart() {
        let directory = tempfile::tempdir().unwrap();
        let data_dir = directory.path();
        let pid = 42;
        let log = daemon_log(data_dir, pid);
        let modified = log.metadata().unwrap().modified().unwrap();

        let warnings = report(
            data_dir,
            Ok(previous(pid)),
            Some(modified + Duration::from_secs(60)),
        );
        assert!(warnings.contains(HOST_RESTARTED), "{warnings}");
        assert!(log.with_extension("crashed.log").exists());
    }

    #[test]
    fn previous_daemon_discards_corrupt_exit_records_but_ignores_temporary_files() {
        let directory = tempfile::tempdir().unwrap();
        let data_dir = directory.path();
        let exit_dir = daemon_exits_dir(data_dir);
        fs::create_dir(&exit_dir).unwrap();
        let corrupt = exit_dir.join("42.json");
        let temporary = exit_dir.join(".tmp.json");
        let subdirectory = exit_dir.join("43.json");
        fs::write(&corrupt, "incomplete").unwrap();
        fs::write(&temporary, "incomplete").unwrap();
        fs::create_dir(&subdirectory).unwrap();

        let warnings = report(data_dir, absent(data_dir), None);
        assert_eq!(warnings.lines().count(), 1, "{warnings}");
        assert!(
            warnings.contains("could not read daemon exit record"),
            "{warnings}"
        );
        assert!(warnings.contains("42.json"), "{warnings}");
        assert!(!corrupt.exists());
        assert!(temporary.is_file());
        assert!(subdirectory.is_dir());
        assert!(report(data_dir, absent(data_dir), None).is_empty());
    }

    #[test]
    fn the_previous_daemon_keeps_its_log_under_a_crashed_name() {
        let data_dir = tempfile::tempdir().unwrap();
        let logs = data_dir.path().join("logs");
        fs::create_dir_all(&logs).unwrap();
        // A dead pid: the previous daemon, another daemon started a few ms
        // later, an unrelated older daemon, and a live process's log started
        // in the same second.
        let dead = u32::MAX - 1;
        let live = std::process::id();
        let names = [
            format!("mj-daemon-20261106T163501.626Z-{dead}.log"),
            format!("mj-daemon-20261106T163501.629Z-{}.log", dead - 1),
            format!("mj-daemon-20261106T120000.000Z-{}.log", dead - 2),
            format!("mj-daemon-20261106T163501.630Z-{live}.log"),
            format!("mj-tui-20261106T163501.198Z-{dead}.log"),
        ];
        for name in &names {
            fs::write(logs.join(name), "log").unwrap();
        }

        let kept = keep_crashed_logs(
            &selected_logs(data_dir.path(), dead, None, &HashSet::new()),
            None,
        );

        assert_eq!(kept.len(), 1);
        let present: std::collections::BTreeSet<String> = fs::read_dir(&logs)
            .unwrap()
            .map(|entry| entry.unwrap().file_name().into_string().unwrap())
            .collect();
        let expected: std::collections::BTreeSet<String> = [
            format!("mj-daemon-20261106T163501.626Z-{dead}.crashed.log"),
            names[1].clone(),
            names[2].clone(),
            names[3].clone(),
            names[4].clone(),
        ]
        .into();
        assert_eq!(present, expected);
        // A second report finds nothing left to rename.
        assert!(
            keep_crashed_logs(
                &selected_logs(data_dir.path(), dead, None, &HashSet::new()),
                None,
            )
            .is_empty()
        );
    }

    #[test]
    fn a_host_boot_after_the_last_sighting_is_reported_as_a_host_restart() {
        let last_seen = UNIX_EPOCH + Duration::from_secs(1_000);
        let after = Some(UNIX_EPOCH + Duration::from_secs(1_300));
        let before = Some(UNIX_EPOCH + Duration::from_secs(500));
        assert_eq!(conclusion(Some(last_seen), after), HOST_RESTARTED);
        assert_eq!(conclusion(Some(last_seen), before), STOPPED_UNCLEANLY);
        // Without both times nothing supports a claim about the host.
        assert_eq!(conclusion(None, after), STOPPED_UNCLEANLY);
        assert_eq!(conclusion(Some(last_seen), None), STOPPED_UNCLEANLY);
    }
}
