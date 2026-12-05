//! Wait for one daemon process and record its abnormal exit.

use std::ffi::OsString;
use std::io::Write;
use std::path::{Path, PathBuf};
use std::process::Command;

use anyhow::{Context, Result};
use chrono::{SecondsFormat, Utc};
use mj_core::daemon_exit::{DAEMON_EXIT_SCHEMA, DaemonExitRecord, write_daemon_exit_record};
use mj_core::daemon_launch::{WaiterDecision, WaiterStart, waiter_at_exit, waiter_at_start};

#[derive(Debug, clap::Args)]
pub(crate) struct DaemonWaitExitArgs {
    #[arg(long)]
    exit_dir: PathBuf,
    #[arg(long, hide = true)]
    launch_id: Option<String>,
    #[arg(long, hide = true)]
    clean_environment: bool,
    #[arg(long, hide = true)]
    keep_env: Vec<OsString>,
    #[arg(required = true, trailing_var_arg = true, allow_hyphen_values = true)]
    command: Vec<OsString>,
}

#[cfg(unix)]
const WAITER_SIGNALS: [libc::c_int; 3] = [libc::SIGINT, libc::SIGTERM, libc::SIGHUP];

fn lock_file_matches_path(file: &std::fs::File, path: &Path) -> Result<bool> {
    let path_metadata = match std::fs::metadata(path) {
        Ok(metadata) => metadata,
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => return Ok(false),
        Err(error) => return Err(error).context("inspect daemon launch waiter path"),
    };
    #[cfg(unix)]
    {
        use std::os::unix::fs::MetadataExt;
        let file_metadata = file
            .metadata()
            .context("inspect daemon launch waiter file")?;
        Ok(
            file_metadata.dev() == path_metadata.dev()
                && file_metadata.ino() == path_metadata.ino(),
        )
    }
    #[cfg(not(unix))]
    {
        let _ = (file, path_metadata);
        Ok(true)
    }
}

fn waiter_start_observation(file: &std::fs::File, path: &Path) -> Result<WaiterStart> {
    match file.try_lock() {
        Ok(()) if lock_file_matches_path(file, path)? => {
            let metadata = file
                .metadata()
                .context("inspect daemon launch waiter file")?;
            Ok(if metadata.len() == 0 {
                WaiterStart::Acquired
            } else {
                WaiterStart::Occupied
            })
        }
        Ok(()) => Ok(WaiterStart::Missing),
        Err(std::fs::TryLockError::WouldBlock) => Ok(WaiterStart::Occupied),
        Err(std::fs::TryLockError::Error(error)) => Err(error).context("lock daemon launch waiter"),
    }
}

fn launch_log_file(
    data_dir: &Path,
    launch_id: Option<&str>,
    child_pid: u32,
    started_at: chrono::DateTime<Utc>,
    prior_logs: &std::collections::HashSet<OsString>,
) -> Option<String> {
    let sidecar = mj_core::config::DataLayout::at(data_dir).daemon_launch_sidecar();
    let recorded = std::fs::read(sidecar)
        .ok()
        .and_then(|bytes| serde_json::from_slice::<mj_core::daemon_exit::DaemonLaunch>(&bytes).ok())
        .filter(|launch| Some(launch.launch_id.as_str()) == launch_id)
        .and_then(|launch| launch.log_file)
        .filter(|name| mj_client::logging::named_daemon_log(data_dir, name).is_some());
    recorded.or_else(|| {
        mj_client::logging::daemon_log_path_since(data_dir, child_pid, Some(started_at), prior_logs)
            .ok()
            .flatten()
            .and_then(|path| path.file_name()?.to_str().map(str::to_owned))
    })
}

pub(crate) fn run(args: DaemonWaitExitArgs) -> Result<()> {
    // Legacy direct waiters have no ID and retain their prior behavior.
    if let Some(id) = args.launch_id.as_deref() {
        anyhow::ensure!(
            mj_core::daemon_exit::valid_launch_id(id),
            "invalid daemon launch ID"
        );
        let data_dir = args
            .exit_dir
            .parent()
            .context("daemon exit directory has no parent")?;
        let path = mj_core::config::DataLayout::at(data_dir).daemon_launch_waiter_lock(id);
        let file = match std::fs::OpenOptions::new()
            .read(true)
            .write(true)
            .open(&path)
        {
            Ok(file) => Some(file),
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => None,
            Err(error) => return Err(error).context("open daemon launch waiter lock"),
        };
        let observation = match &file {
            None => WaiterStart::Missing,
            Some(file) => waiter_start_observation(file, &path)?,
        };
        match waiter_at_start(observation) {
            WaiterDecision::Exit => return Ok(()),
            WaiterDecision::Spawn => {}
            WaiterDecision::RecordExit => unreachable!("waiter has not spawned"),
        }
        let mut file = file.expect("acquired waiter file");
        let written = writeln!(file, "{}", std::process::id())
            .and_then(|()| file.flush())
            .context("write daemon exit waiter pid");
        // This subcommand exits when run returns. File handles are non-inheritable
        // across exec, so leaking this one holds the lock until process exit
        // without leaving it in the daemon or its children.
        std::mem::forget(file);
        written?;
    }

    let (program, child_args) = args
        .command
        .split_first()
        .context("missing daemon program")?;
    let mut command = Command::new(program);
    if args.clean_environment {
        command.env_clear();
        for name in &args.keep_env {
            if let Some(value) = std::env::var_os(name) {
                command.env(name, value);
            }
        }
    }
    #[cfg(target_os = "linux")]
    {
        // systemd-run execs the live waiter's inode, which survives an upgrade.
        let executable = OsString::from(format!("/proc/{}/exe", std::process::id()));
        command.args(child_args.iter().map(|arg| {
            if program != "/proc/self/exe" && arg == "/proc/self/exe" {
                &executable
            } else {
                arg
            }
        }));
    }
    #[cfg(not(target_os = "linux"))]
    command.args(child_args);

    // Arguments are not inherited by the daemon's workers or other children.
    if let Some(id) = &args.launch_id {
        command.args(["--launch-id", id]);
    }

    #[cfg(unix)]
    {
        use std::ffi::OsStr;
        use std::os::unix::process::CommandExt;
        use std::path::Path;

        if (program == "/proc/self/exe" || Path::new(program).file_name() == Some(OsStr::new("mj")))
            && child_args.first().map(OsString::as_os_str) == Some(OsStr::new("daemon-run"))
        {
            command.arg0("mj");
        }

        // SAFETY: These are valid signals and the waiter is single-threaded.
        unsafe {
            for signal in WAITER_SIGNALS {
                libc::signal(signal, libc::SIG_IGN);
            }
            command.pre_exec(|| {
                // Ignored dispositions survive exec. Restore defaults in the
                // child so the daemon can install its own shutdown handlers.
                for signal in WAITER_SIGNALS {
                    if libc::signal(signal, libc::SIG_DFL) == libc::SIG_ERR {
                        return Err(std::io::Error::last_os_error());
                    }
                }
                Ok(())
            });
        }
    }

    #[cfg(windows)]
    {
        use std::os::windows::process::CommandExt as _;
        use windows_sys::Win32::System::Threading::{CREATE_NEW_PROCESS_GROUP, CREATE_NO_WINDOW};

        // Creation flags from `spawn_detached` are not inherited by this child.
        // Keep the daemon in its own hidden console and process group.
        command.creation_flags(CREATE_NO_WINDOW | CREATE_NEW_PROCESS_GROUP);
    }

    let started_at = Utc::now();
    let data_dir = args.exit_dir.parent();
    let prior_logs = data_dir
        .map(mj_client::logging::existing_daemon_log_names)
        .unwrap_or_default();
    // Inherit stdio without creating any pipes. The waiter owns no daemon state.
    let mut child = command
        .spawn()
        .with_context(|| format!("spawn daemon program {program:?}"))?;
    let child_pid = child.id();
    let status = child.wait().context("wait for daemon process")?;
    match waiter_at_exit(status.code()) {
        WaiterDecision::Exit => return Ok(()),
        WaiterDecision::RecordExit => {}
        WaiterDecision::Spawn => unreachable!("daemon has exited"),
    }

    #[cfg(unix)]
    let (signal, signal_name, core_dumped) = {
        use mj_core::daemon_exit::unix_signal_name;
        use std::os::unix::process::ExitStatusExt;
        let signal = status.signal();
        (
            signal,
            signal.and_then(unix_signal_name).map(str::to_owned),
            signal.map(|_| status.core_dumped()),
        )
    };
    #[cfg(not(unix))]
    let (signal, signal_name, core_dumped) = (None, None, None);

    let log_file = data_dir.and_then(|data_dir| {
        launch_log_file(
            data_dir,
            args.launch_id.as_deref(),
            child_pid,
            started_at,
            &prior_logs,
        )
    });
    let record = DaemonExitRecord {
        schema: DAEMON_EXIT_SCHEMA,
        pid: child_pid,
        waiter_pid: Some(std::process::id()),
        launch_id: args.launch_id.clone(),
        log_file,
        exited_at: Utc::now().to_rfc3339_opts(SecondsFormat::Secs, true),
        exit_code: status.code(),
        signal,
        signal_name,
        core_dumped,
    };
    if let Err(error) = write_daemon_exit_record(&args.exit_dir, &record) {
        eprintln!("could not record exit of daemon {child_pid}: {error:#}");
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[cfg(unix)]
    #[test]
    fn waiter_records_new_daemon_log_and_excludes_preexisting_pid_log() {
        const CHILD: &str = "MJ_TEST_WAITER_LOG_RECORD";
        const TEST: &str = "daemon::wait_exit::tests::waiter_records_new_daemon_log_and_excludes_preexisting_pid_log";
        if crate::test_support::rerun_in_isolated_child(CHILD, TEST) {
            return;
        }
        let layout = mj_core::config::DataLayout::current();
        std::fs::create_dir_all(layout.logs_dir()).unwrap();
        let old = "mj-daemon-20990101T000000.000Z-42.log";
        std::fs::write(layout.logs_dir().join(old), "old").unwrap();
        let prior = mj_client::logging::existing_daemon_log_names(layout.root());
        assert_eq!(
            launch_log_file(layout.root(), None, 42, Utc::now(), &prior),
            None
        );
        let id = "a".repeat(64);
        let sidecar = mj_core::daemon_exit::DaemonLaunch {
            pid: 42,
            launch_id: id.clone(),
            log_file: Some(old.to_owned()),
        };
        std::fs::write(
            layout.daemon_launch_sidecar(),
            serde_json::to_vec(&sidecar).unwrap(),
        )
        .unwrap();
        assert_eq!(
            launch_log_file(layout.root(), Some(&id), 99, Utc::now(), &prior),
            Some(old.to_owned())
        );
        assert_eq!(
            launch_log_file(layout.root(), Some(&"b".repeat(64)), 42, Utc::now(), &prior),
            None
        );
        std::fs::remove_file(layout.daemon_launch_sidecar()).unwrap();
        run(DaemonWaitExitArgs {
            exit_dir: layout.daemon_exits_dir(),
            launch_id: None,
            clean_environment: false,
            keep_env: Vec::new(),
            command: vec![
                "/bin/sh".into(),
                "-c".into(),
                "printf log > \"$1/mj-daemon-20990101T000000.000Z-$$.log\"; exit 4".into(),
                "sh".into(),
                layout.logs_dir().into_os_string(),
            ],
        })
        .unwrap();
        let entries: Vec<_> = std::fs::read_dir(layout.daemon_exits_dir())
            .unwrap()
            .collect();
        assert_eq!(entries.len(), 1);
        let record = mj_core::daemon_exit::read_daemon_exit_record(
            &entries.into_iter().next().unwrap().unwrap().path(),
        )
        .unwrap();
        assert_eq!(record.exit_code, Some(4));
        assert_eq!(
            record.log_file,
            Some(format!("mj-daemon-20990101T000000.000Z-{}.log", record.pid))
        );
    }

    #[cfg(unix)]
    #[test]
    fn waiter_lock_lives_until_exit_and_is_not_inherited_by_child() {
        use std::process::Stdio;
        use std::time::{Duration, Instant};

        const CHILD: &str = "MJ_TEST_WAITER_LOCK_LIFETIME";
        const TEST: &str =
            "daemon::wait_exit::tests::waiter_lock_lives_until_exit_and_is_not_inherited_by_child";
        let id = "c".repeat(64);
        if let Some(root) = std::env::var_os(CHILD) {
            let root = PathBuf::from(root);
            run(DaemonWaitExitArgs {
                exit_dir: root.join("daemon-exits"),
                launch_id: Some(id),
                clean_environment: false,
                keep_env: Vec::new(),
                command: vec![
                    "/bin/sh".into(),
                    "-c".into(),
                    "/bin/sh -c 'echo $$ > \"$MJ_TEST_WAITER_LOCK_LIFETIME/grandchild.pid\"; exec /bin/sleep 60' </dev/null >/dev/null 2>&1 & exit 0".into(),
                ],
            })
            .unwrap();
            std::fs::write(root.join("run-returned"), b"ready").unwrap();
            loop {
                std::thread::park();
            }
        }

        struct Fixture {
            waiter: std::process::Child,
            grandchild_pid: PathBuf,
        }
        impl Drop for Fixture {
            fn drop(&mut self) {
                let _ = self.waiter.kill();
                let _ = self.waiter.wait();
                if let Ok(pid) = std::fs::read_to_string(&self.grandchild_pid)
                    && let Ok(pid) = pid.trim().parse::<libc::pid_t>()
                    && pid > 0
                {
                    // SAFETY: the PID belongs to this test's sleeping child.
                    unsafe { libc::kill(pid, libc::SIGKILL) };
                    for _ in 0..200 {
                        if !mj_client::daemon::process_is_alive(pid as u32) {
                            break;
                        }
                        std::thread::sleep(Duration::from_millis(10));
                    }
                }
            }
        }

        let directory = tempfile::tempdir().unwrap();
        let layout = mj_core::config::DataLayout::at(directory.path());
        std::fs::create_dir_all(layout.daemon_launches_dir()).unwrap();
        let path = layout.daemon_launch_waiter_lock(&id);
        std::fs::File::create(&path).unwrap();
        let mut command = Command::new(std::env::current_exe().unwrap());
        command
            .args(["--exact", TEST])
            .env(CHILD, directory.path())
            .stdout(Stdio::null())
            .stderr(Stdio::null());
        let mut fixture = Fixture {
            waiter: mj_core::subprocess::spawn_child(&mut command).unwrap(),
            grandchild_pid: directory.path().join("grandchild.pid"),
        };
        let deadline = Instant::now() + Duration::from_secs(10);
        while !directory.path().join("run-returned").exists()
            || !std::fs::read_to_string(&fixture.grandchild_pid)
                .is_ok_and(|pid| pid.trim().parse::<u32>().is_ok())
        {
            assert!(
                fixture.waiter.try_wait().unwrap().is_none(),
                "waiter exited early"
            );
            assert!(
                Instant::now() < deadline,
                "waiter fixture did not become ready"
            );
            std::thread::sleep(Duration::from_millis(10));
        }
        let grandchild: u32 = std::fs::read_to_string(&fixture.grandchild_pid)
            .unwrap()
            .trim()
            .parse()
            .unwrap();
        assert!(mj_client::daemon::process_is_alive(grandchild));
        let probe = std::fs::OpenOptions::new()
            .read(true)
            .write(true)
            .open(&path)
            .unwrap();
        assert!(matches!(
            probe.try_lock(),
            Err(std::fs::TryLockError::WouldBlock)
        ));
        fixture.waiter.kill().unwrap();
        fixture.waiter.wait().unwrap();
        assert!(mj_client::daemon::process_is_alive(grandchild));
        probe
            .try_lock()
            .expect("daemon child retained the waiter lock");
        probe.unlock().unwrap();
    }

    #[cfg(unix)]
    #[test]
    fn waiter_does_not_spawn_after_its_open_lock_is_unlinked_or_replaced() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("waiter.lock");
        let file = std::fs::File::create(&path).unwrap();
        assert!(lock_file_matches_path(&file, &path).unwrap());
        assert_eq!(
            waiter_start_observation(&file, &path).unwrap(),
            WaiterStart::Acquired
        );
        file.unlock().unwrap();

        std::fs::remove_file(&path).unwrap();
        assert!(!lock_file_matches_path(&file, &path).unwrap());
        let missing = waiter_start_observation(&file, &path).unwrap();
        assert_eq!(missing, WaiterStart::Missing);
        assert_eq!(waiter_at_start(missing), WaiterDecision::Exit);
        file.unlock().unwrap();

        std::fs::File::create(&path).unwrap();
        assert!(!lock_file_matches_path(&file, &path).unwrap());
        let replaced = waiter_start_observation(&file, &path).unwrap();
        assert_eq!(replaced, WaiterStart::Missing);
        assert_eq!(waiter_at_start(replaced), WaiterDecision::Exit);
        file.unlock().unwrap();
    }

    #[cfg(unix)]
    #[test]
    fn service_waiter_drops_manager_environment_not_in_launch() {
        const CHILD: &str = "MJ_TEST_WAITER_CLEAN_ENV";
        const TEST: &str =
            "daemon::wait_exit::tests::service_waiter_drops_manager_environment_not_in_launch";
        if let Some(root) = std::env::var_os(CHILD) {
            let root = PathBuf::from(root);
            run(DaemonWaitExitArgs {
                exit_dir: root.join("daemon-exits"),
                launch_id: None,
                clean_environment: true,
                keep_env: vec!["HOME".into()],
                command: vec![
                    "/bin/sh".into(),
                    "-c".into(),
                    "test -z \"${CLAUDE_CONFIG_DIR+x}\" && test \"$HOME\" = \"$1\" || exit 42"
                        .into(),
                    "sh".into(),
                    root.into_os_string(),
                ],
            })
            .unwrap();
            assert!(!root_has_exit_record(&std::env::var_os(CHILD).unwrap()));
            return;
        }
        let directory = tempfile::tempdir().unwrap();
        let mut command = Command::new(std::env::current_exe().unwrap());
        command
            .env_clear()
            .env(CHILD, directory.path())
            .env("HOME", directory.path())
            .env("CLAUDE_CONFIG_DIR", "/manager/real-profile")
            .args(["--exact", TEST]);
        let output = mj_core::subprocess::run_with_input(&mut command, b"").unwrap();
        assert!(
            output.status.success(),
            "{}",
            String::from_utf8_lossy(&output.stderr)
        );
    }

    #[cfg(unix)]
    fn root_has_exit_record(root: &std::ffi::OsStr) -> bool {
        std::fs::read_dir(PathBuf::from(root).join("daemon-exits"))
            .is_ok_and(|mut entries| entries.next().is_some())
    }

    #[test]
    fn sequential_waiter_does_not_reuse_a_claimed_lock_file() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("waiter.lock");
        let mut first = std::fs::OpenOptions::new()
            .read(true)
            .write(true)
            .create_new(true)
            .open(&path)
            .unwrap();
        assert_eq!(
            waiter_start_observation(&first, &path).unwrap(),
            WaiterStart::Acquired
        );
        writeln!(&mut first, "{}", std::process::id()).unwrap();
        first.unlock().unwrap();
        let second = std::fs::OpenOptions::new()
            .read(true)
            .write(true)
            .open(&path)
            .unwrap();
        let observation = waiter_start_observation(&second, &path).unwrap();
        assert_eq!(observation, WaiterStart::Occupied);
        assert_eq!(waiter_at_start(observation), WaiterDecision::Exit);
        second.unlock().unwrap();
    }
}
