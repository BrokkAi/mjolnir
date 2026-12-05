//! Wait for one daemon process and record its abnormal exit.

use std::ffi::OsString;
use std::io::Write;
use std::path::PathBuf;
use std::process::Command;

use anyhow::{Context, Result};
use chrono::{SecondsFormat, Utc};
use mj_core::daemon_exit::{
    DAEMON_EXIT_SCHEMA, DaemonExitRecord, STORE_OWNED_EXIT_CODE, SUPERSEDED_LAUNCH_EXIT_CODE,
    write_daemon_exit_record,
};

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

pub(crate) fn run(args: DaemonWaitExitArgs) -> Result<()> {
    // Legacy direct waiters have no ID and retain their prior behavior.
    let _lock = if let Some(id) = args.launch_id.as_deref() {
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
            Ok(file) => file,
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => {
                eprintln!("daemon launch waiter was cleaned up; not starting its daemon");
                return Ok(());
            }
            Err(error) => return Err(error).context("open daemon launch waiter lock"),
        };
        // Only an Unknown, manager-unreachable launch has a fallback. It may
        // wait for the service waiter for the daemon's lifetime, then the
        // store-lock admission check rejects it if the launch has ended.
        match file.try_lock() {
            Ok(()) => {}
            Err(std::fs::TryLockError::WouldBlock) => {
                eprintln!("waiting for another waiter of this daemon launch");
                file.lock().context("wait for daemon launch waiter")?;
            }
            Err(std::fs::TryLockError::Error(error)) => {
                return Err(error).context("lock daemon launch waiter");
            }
        }
        let lock = mj_core::file_lock::FileLock::new(file);
        lock.file()
            .set_len(0)
            .context("clear daemon exit waiter pid")?;
        writeln!(&mut lock.file(), "{}", std::process::id())
            .context("write daemon exit waiter pid")?;
        Some(lock)
    } else {
        None
    };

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

    // Inherit stdio without creating any pipes. The waiter owns no daemon state.
    let mut child = command
        .spawn()
        .with_context(|| format!("spawn daemon program {program:?}"))?;
    let child_pid = child.id();
    let status = child.wait().context("wait for daemon process")?;
    if matches!(
        status.code(),
        Some(0 | STORE_OWNED_EXIT_CODE | SUPERSEDED_LAUNCH_EXIT_CODE)
    ) {
        return Ok(());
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

    let record = DaemonExitRecord {
        schema: DAEMON_EXIT_SCHEMA,
        pid: child_pid,
        waiter_pid: Some(std::process::id()),
        launch_id: args.launch_id.clone(),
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

#[cfg(all(test, unix))]
mod tests {
    use super::*;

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

    fn root_has_exit_record(root: &std::ffi::OsStr) -> bool {
        std::fs::read_dir(PathBuf::from(root).join("daemon-exits"))
            .is_ok_and(|mut entries| entries.next().is_some())
    }
}
