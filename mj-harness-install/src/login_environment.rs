//! Target-account shell exports, isolated from the process that launched Mjolnir.
//!
//! Discovery starts the account's shell as an interactive login shell, the way a
//! terminal starts it, so the version managers people actually install (nvm,
//! pyenv, asdf, mise, volta, sdkman, Homebrew on Linux) put their tools on
//! `PATH`. The shell still starts from a cleared, seeded environment, so nothing
//! the launcher exported can leak into a session.

use std::collections::BTreeMap;

use anyhow::{Context, Result};

pub type Environment = BTreeMap<String, String>;

static ENVIRONMENT: tokio::sync::OnceCell<Environment> = tokio::sync::OnceCell::const_new();

/// The worker's internal re-exec passes a resolved environment explicitly.
/// Seed the cache before starting its runtime, without another shell startup.
/// Only that re-exec may call this: a process environment is not a login
/// environment, so tests resolve through `resolve()` like every other launch.
pub fn initialize_from_parent() -> Result<()> {
    let environment = std::env::vars_os()
        .map(|(name, value)| {
            Ok((
                name.into_string()
                    .map_err(|_| anyhow::anyhow!("login environment name is not UTF-8"))?,
                value
                    .into_string()
                    .map_err(|_| anyhow::anyhow!("login environment value is not UTF-8"))?,
            ))
        })
        .collect::<Result<Environment>>()?;
    ENVIRONMENT
        .set(environment)
        .map_err(|_| anyhow::anyhow!("login environment already initialized"))
}

/// Successful discovery is shared by session launches in this process. Failed
/// startup is reported and may be retried; it never authorizes ambient inheritance.
pub async fn resolve() -> Result<&'static Environment> {
    ENVIRONMENT
        .get_or_try_init(|| async {
            // Test builds get one fixed environment. A login shell's startup
            // would count against test deadlines and depend on the host's
            // profile (.agents/plans/guardian-review-escalation.md:56-57), and
            // no MJ_* variable from the session running the tests may leak in.
            // Every test sees the same environment whichever runs first (#1859).
            if cfg!(feature = "test-login-environment") {
                return Ok([
                    "PATH", "HOME", "USER", "LOGNAME", "SHELL", "TMPDIR", "LANG", "LC_ALL",
                    "LC_CTYPE", "TERM",
                ]
                .into_iter()
                .filter_map(|name| {
                    std::env::var(name)
                        .ok()
                        .map(|value| (name.to_owned(), value))
                })
                .collect());
            }
            let cancellation = mj_core::subprocess::scoped_preparation_cancellation();
            mj_core::runtime::spawn_blocking(move || discover_with_cancellation(cancellation))
                .await
                .context("target login environment task failed")?
        })
        .await
}

pub async fn with_overrides(overrides: &Environment) -> Result<Environment> {
    let mut environment = resolve().await?.clone();
    environment.extend(overrides.clone());
    Ok(environment)
}

/// Restore the container image's declared environment onto a discovered login
/// environment.
///
/// A login shell started with a minimal seed reproduces only what a profile
/// script exports. An image that declares variables with `ENV` (for example
/// `RUSTUP_HOME` or `PLAYWRIGHT_BROWSERS_PATH`) rather than through
/// `/etc/profile.d` therefore loses them, and processes the worker launches
/// resolve their toolchains against the wrong locations. In a fresh container
/// the worker's own process environment is exactly the image's `ENV` plus the
/// values the controller passed at `run`, with no host pollution, because the
/// container is a clean namespace. This carries the keys `discovered` lacks
/// from that `ambient` environment: keys the login shell already produced (such
/// as `PATH` and `HOME`) are left untouched, launcher and shell internals are
/// never carried, and credentials are left to the controller's own token
/// mechanism. The caller applies its deliberate `target_environment` on top, so
/// those still win.
///
/// This must only run for container targets, where the ambient environment is
/// the image's. On a bare or localhost target the ambient environment is the
/// user's shell, and carrying it would defeat the isolation `discover` exists
/// to provide.
pub fn overlay_image_environment(
    discovered: &mut Environment,
    ambient: impl IntoIterator<Item = (String, String)>,
) {
    for (name, value) in ambient {
        if discovered.contains_key(&name) || !carries_image_variable(&name) {
            continue;
        }
        discovered.insert(name, value);
    }
}

/// Whether an ambient variable is part of the image's contract rather than
/// launcher noise or a credential handled elsewhere.
fn carries_image_variable(name: &str) -> bool {
    !(name.is_empty()
        // The worker's own launcher and re-exec internals.
        || name.starts_with("MJ_")
        // Shell bookkeeping the login shell already re-derives for itself.
        || matches!(name, "_" | "SHLVL" | "PWD" | "OLDPWD")
        // Tokens flow through the session's token file, not the image
        // contract: the worker keeps the container's token there before its
        // re-exec, and the controller's credential sync updates it.
        || matches!(name, "GH_TOKEN" | "GITHUB_TOKEN"))
}

/// Minimal account identity for recovery that must not depend on shell startup.
#[cfg(unix)]
pub fn bootstrap() -> Result<Environment> {
    Account::current()?.environment()
}

#[cfg(not(unix))]
pub fn bootstrap() -> Result<Environment> {
    anyhow::bail!("target login environment requires a Unix account")
}

#[cfg(not(any(unix, windows)))]
pub fn discover() -> Result<Environment> {
    anyhow::bail!("target login environment requires a Unix account")
}

/// Ask Windows to build the account's registry-backed environment, including
/// expanded values and the combined system/user PATH. Never inherit the
/// caller's session overlay (bInherit = FALSE).
/// https://learn.microsoft.com/windows/win32/api/userenv/nf-userenv-createenvironmentblock
#[cfg(windows)]
pub fn discover() -> Result<Environment> {
    use std::os::windows::io::{AsRawHandle, FromRawHandle, OwnedHandle};
    use windows_sys::Win32::{
        Security::{TOKEN_DUPLICATE, TOKEN_QUERY},
        System::{
            Environment::{CreateEnvironmentBlock, DestroyEnvironmentBlock},
            Threading::{GetCurrentProcess, OpenProcessToken},
        },
    };

    let mut token = std::ptr::null_mut();
    // SAFETY: token points to writable handle storage; the pseudo process
    // handle is valid for this process. Success transfers token ownership.
    if unsafe {
        OpenProcessToken(
            GetCurrentProcess(),
            TOKEN_QUERY | TOKEN_DUPLICATE,
            &mut token,
        )
    } == 0
    {
        return Err(std::io::Error::last_os_error()).context("open account environment token");
    }
    // SAFETY: OpenProcessToken returned a new owned handle.
    let token = unsafe { OwnedHandle::from_raw_handle(token) };
    let mut block = std::ptr::null_mut();
    // SAFETY: the token remains live and block is writable output storage.
    if unsafe { CreateEnvironmentBlock(&mut block, token.as_raw_handle(), 0) } == 0 {
        return Err(std::io::Error::last_os_error()).context("build account environment");
    }
    struct Block(*mut std::ffi::c_void);
    impl Drop for Block {
        fn drop(&mut self) {
            // SAFETY: this allocation came from CreateEnvironmentBlock and
            // has not been released or modified.
            if unsafe { DestroyEnvironmentBlock(self.0) } == 0 {
                tracing::warn!(error = %std::io::Error::last_os_error(), "release account environment");
            }
        }
    }
    let block = Block(block);
    let mut environment = Environment::new();
    let mut entry = block.0.cast::<u16>();
    // SAFETY: Windows returns a double-NUL terminated sequence of NUL
    // terminated UTF-16 entries. The allocation remains live through parsing.
    unsafe {
        while *entry != 0 {
            let mut length = 0;
            while *entry.add(length) != 0 {
                length += 1;
            }
            let text = String::from_utf16(std::slice::from_raw_parts(entry, length))
                .context("account environment is not valid UTF-16")?;
            // Windows drive-current-directory entries start with '=' and
            // belong to the process, not the account environment.
            if let Some((name, value)) = text.split_once('=')
                && !name.is_empty()
            {
                environment.insert(name.to_owned(), value.to_owned());
            }
            entry = entry.add(length + 1);
        }
    }
    Ok(environment)
}

/// How long the login-shell probe may run. The probe reproduces everything a
/// terminal session pays at shell startup — version managers, profile
/// scripts, prompt setup — so on a loaded host it can take far longer than a
/// profile read, and any fixed budget smaller than the worker-startup budget
/// fails spawns that the controller's own wait would have outlasted.
///
/// This budget is the controller's worker-startup ceiling
/// (`WORKER_STARTUP_CONNECT_CEILING`, 300s) minus 60s the launch itself can
/// spend reaching the probe on a loaded machine, so the probe deadline always
/// fires before the startup wait would give up on a living worker. While the
/// probe runs, the worker records the
/// [`mj_core::relay::WORKER_STARTUP_STEP_LOGIN_ENVIRONMENT`] startup step, and
/// the startup wait defers to this deadline for exactly that step; the test
/// `login_probe_deadline_fits_inside_the_worker_startup_ceiling` pins the
/// ordering so the two cannot silently disagree. The probe records its own
/// exit when the deadline passes, so the worker's own sentence, not the wait
/// giving up, is what a too-slow startup reports. The 240s comes from that
/// measured ceiling; it is not an independent guess at how long a shell may
/// take.
pub const LOGIN_ENVIRONMENT_PROBE_TIMEOUT: std::time::Duration =
    std::time::Duration::from_secs(240);

#[cfg(unix)]
pub fn discover() -> Result<Environment> {
    discover_with_cancellation(None)
}

#[cfg(unix)]
fn discover_with_cancellation(
    cancellation: Option<tokio_util::sync::CancellationToken>,
) -> Result<Environment> {
    let started = std::time::Instant::now();
    let account = Account::current()?;
    let shell = account.shell.clone();
    let environment = discover_account(account, LOGIN_ENVIRONMENT_PROBE_TIMEOUT, cancellation)?;
    let path_entries = environment
        .get("PATH")
        .map(|path| std::env::split_paths(path).count())
        .unwrap_or(0);
    tracing::info!(
        shell = %shell.display(),
        elapsed_ms = started.elapsed().as_millis() as u64,
        path_entries,
        "resolved the account's shell environment"
    );
    Ok(environment)
}

#[cfg(not(unix))]
fn discover_with_cancellation(
    _cancellation: Option<tokio_util::sync::CancellationToken>,
) -> Result<Environment> {
    discover()
}

/// The shell the probe starts, for diagnostics that explain where a session's
/// environment came from.
#[cfg(unix)]
pub fn account_shell() -> Result<std::path::PathBuf> {
    Ok(Account::current()?.shell)
}

#[cfg(not(unix))]
pub fn account_shell() -> Result<std::path::PathBuf> {
    anyhow::bail!("target shell environment requires a Unix account")
}

/// The effective user's account name from the account database, as Node's
/// `os.userInfo().username` reports it.
#[cfg(unix)]
pub fn account_name() -> Result<String> {
    Ok(Account::current()?.user)
}

#[cfg(not(unix))]
pub fn account_name() -> Result<String> {
    anyhow::bail!("account names come from the Unix account database")
}

#[cfg(unix)]
struct Account {
    user: String,
    home: std::path::PathBuf,
    shell: std::path::PathBuf,
}

#[cfg(unix)]
impl Account {
    fn environment(&self) -> Result<Environment> {
        let shell = self
            .shell
            .to_str()
            .context("target shell path is not UTF-8")?;
        let home = self
            .home
            .to_str()
            .context("target home path is not UTF-8")?;
        Ok(Environment::from([
            ("HOME".into(), home.into()),
            ("USER".into(), self.user.clone()),
            ("LOGNAME".into(), self.user.clone()),
            ("SHELL".into(), shell.into()),
            (
                "PATH".into(),
                "/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin".into(),
            ),
        ]))
    }

    fn current() -> Result<Self> {
        use std::ffi::CStr;
        let mut buffer = vec![0u8; 16384];
        loop {
            let mut entry = std::mem::MaybeUninit::<libc::passwd>::uninit();
            let mut result = std::ptr::null_mut();
            // SAFETY: getpwuid_r writes into live, correctly sized storage; all
            // returned strings are copied before the backing buffer is dropped.
            let status = unsafe {
                libc::getpwuid_r(
                    libc::geteuid(),
                    entry.as_mut_ptr(),
                    buffer.as_mut_ptr().cast(),
                    buffer.len(),
                    &mut result,
                )
            };
            if status == libc::ERANGE && buffer.len() < 1024 * 1024 {
                buffer.resize(buffer.len() * 2, 0);
                continue;
            }
            anyhow::ensure!(
                status == 0,
                "read target account: {}",
                std::io::Error::from_raw_os_error(status)
            );
            anyhow::ensure!(
                !result.is_null(),
                "target account is absent from the account database"
            );
            // SAFETY: a successful lookup initialized entry and its string pointers.
            let (user, home, shell) = unsafe {
                let entry = entry.assume_init();
                (
                    CStr::from_ptr(entry.pw_name).to_str()?.to_owned(),
                    CStr::from_ptr(entry.pw_dir).to_str()?.to_owned(),
                    CStr::from_ptr(entry.pw_shell).to_str()?.to_owned(),
                )
            };
            let shell = if shell.is_empty() {
                std::path::PathBuf::from("/bin/sh")
            } else {
                std::path::PathBuf::from(shell)
            };
            // Let a subprocess fixture substitute a deliberately slow shell.
            let shell = if mj_core::test_hooks::test_hooks_enabled()
                && let Some(shell) = std::env::var_os("MJ_TEST_ACCOUNT_SHELL")
            {
                std::path::PathBuf::from(shell)
            } else {
                shell
            };
            return Ok(Self {
                user,
                home: home.into(),
                shell,
            });
        }
    }
}

/// Reproduce the environment a terminal gives this account.
///
/// POSIX shells use `-l` to read login startup files (`/etc/profile`,
/// `~/.zprofile`). C shells instead identify a login shell by a leading dash in
/// `argv[0]` (`-tcsh` or `-csh`) and reject `-l`. In both families, `-i` reads
/// the interactive startup files (`~/.zshrc`, `~/.bashrc`, `~/.tcshrc`) where
/// version managers install themselves. A terminal starts a single shell that
/// is both, so the probe starts the account's shell the same way.
#[cfg(unix)]
fn discover_account(
    account: Account,
    timeout: std::time::Duration,
    cancellation: Option<tokio_util::sync::CancellationToken>,
) -> Result<Environment> {
    use mj_core::targets::CommandExecutor;

    // Every caller starts an interactive shell in an owned process group.
    // Its terminal policy must be the same with or without cancellation.
    let mut executor = mj_core::targets::CancellableProcessExecutor::with_timeout(timeout)
        .with_foreground_terminal();
    if let Some(cancellation) = cancellation {
        executor = executor.with_cancellation(cancellation);
    }
    let mut nonce = [0u8; 16];
    getrandom::fill(&mut nonce)
        .map_err(|error| anyhow::anyhow!("create login capture marker: {error}"))?;
    let nonce = nonce
        .iter()
        .map(|byte| format!("{byte:02x}"))
        .collect::<String>();
    let marker = format!("\0MJ_LOGIN_{nonce}\0");
    // Absolute env prevents a profile alias or PATH change from replacing the
    // exporter. exec avoids logout hooks being appended to the captured records.
    let script = format!("printf '\\000MJ_LOGIN_{nonce}\\000'; exec /usr/bin/env -0");
    let mut probe = login_shell_command(&account.shell, &script)?;
    probe.command.clear_env = true;
    probe.command.cwd = Some(account.home.clone());
    probe.command.env = account.environment()?;
    let output = if probe.script_on_stdin {
        let mut input = std::io::Cursor::new(script.as_bytes());
        executor.execute_with_stdin(&probe.command, &mut input)?
    } else {
        executor.execute(&probe.command)?
    };
    // Startup output can contain secrets. Never include it in errors or logs.
    anyhow::ensure!(
        output.status == 0,
        "target login shell exited with status {}",
        output.status
    );
    parse(&output.stdout, marker.as_bytes())
}

#[cfg(unix)]
struct LoginShellProbe {
    command: mj_core::targets::CommandSpec,
    script_on_stdin: bool,
}

#[cfg(unix)]
fn login_shell_command(shell: &std::path::Path, script: &str) -> Result<LoginShellProbe> {
    let shell_text = shell.to_str().context("target shell path is not UTF-8")?;
    let (command, script_on_stdin) = match csh_login_argv0(shell) {
        // `-c` leaves `$?prompt` unset while startup files run, even with
        // `-i`. C-shell files commonly guard terminal setup with that flag.
        Some(arg0) => (
            mj_core::targets::CommandSpec::new(shell_text, ["-i", "-s"]).arg0(arg0),
            true,
        ),
        None => (
            mj_core::targets::CommandSpec::new(shell_text, ["-l", "-i", "-c", script]),
            false,
        ),
    };
    Ok(LoginShellProbe {
        command: command.purpose("initialize target shell environment"),
        script_on_stdin,
    })
}

#[cfg(unix)]
fn csh_login_argv0(shell: &std::path::Path) -> Option<&'static str> {
    match shell.file_name()?.to_str()? {
        "tcsh" => Some("-tcsh"),
        "csh" => Some("-csh"),
        _ => None,
    }
}

#[cfg(unix)]
fn parse(output: &[u8], marker: &[u8]) -> Result<Environment> {
    let start = output
        .windows(marker.len())
        .position(|part| part == marker)
        .context("target login shell did not produce an environment frame")?
        + marker.len();
    let records = &output[start..];
    anyhow::ensure!(
        records.ends_with(&[0]),
        "target login environment was truncated"
    );
    let mut environment = Environment::new();
    for record in records[..records.len() - 1].split(|byte| *byte == 0) {
        let record =
            std::str::from_utf8(record).context("target login environment is not UTF-8")?;
        let (name, value) = record
            .split_once('=')
            .context("invalid target login environment record")?;
        anyhow::ensure!(!name.is_empty(), "empty target login environment name");
        environment.insert(name.into(), value.into());
    }
    anyhow::ensure!(
        environment
            .get("PATH")
            .is_some_and(|value| !value.is_empty()),
        "target login environment has no PATH"
    );
    Ok(environment)
}

#[cfg(all(test, unix))]
mod tests {
    use super::*;
    use mj_core::targets::{BoundedProcessExecutor, CommandExecutor, CommandSpec};
    use std::time::{Duration, Instant};

    // Hard-won: af22566c: rebuilding the environment from login exports dropped required container image variables
    #[test]
    fn image_overlay_carries_absent_image_variables_only() {
        let mut discovered = Environment::from([
            ("PATH".into(), "/login/bin:/usr/bin".into()),
            ("HOME".into(), "/home/hel".into()),
        ]);
        let ambient = [
            // Image ENV a profile script never re-exported: carried.
            ("RUSTUP_HOME".to_owned(), "/usr/local/rustup".to_owned()),
            (
                "PLAYWRIGHT_BROWSERS_PATH".to_owned(),
                "/ms-playwright".to_owned(),
            ),
            // The login shell already built PATH and HOME: left untouched.
            ("PATH".to_owned(), "/image/only".to_owned()),
            ("HOME".to_owned(), "/root".to_owned()),
            // Launcher, shell, and credential noise: never carried.
            ("MJ_DISCOVER_LOGIN_PATH".to_owned(), "1".to_owned()),
            ("SHLVL".to_owned(), "3".to_owned()),
            ("GH_TOKEN".to_owned(), "secret".to_owned()),
        ];

        overlay_image_environment(&mut discovered, ambient);

        assert_eq!(discovered["RUSTUP_HOME"], "/usr/local/rustup");
        assert_eq!(discovered["PLAYWRIGHT_BROWSERS_PATH"], "/ms-playwright");
        assert_eq!(discovered["PATH"], "/login/bin:/usr/bin");
        assert_eq!(discovered["HOME"], "/home/hel");
        assert!(!discovered.contains_key("MJ_DISCOVER_LOGIN_PATH"));
        assert!(!discovered.contains_key("SHLVL"));
        assert!(!discovered.contains_key("GH_TOKEN"));
    }

    fn account(home: &std::path::Path) -> Account {
        Account {
            user: "fixture-user".into(),
            home: home.into(),
            shell: home.join("login shell"),
        }
    }

    fn fixture() -> tempfile::TempDir {
        let home = tempfile::tempdir().unwrap();
        // Link to the checked-in fixture shell rather than writing one here.
        // This test binary is multi-threaded and other tests spawn processes; a
        // thread that forks while our write descriptor is still open leaves a
        // child holding it, and the exec then fails with ETXTBSY. The name
        // keeps its space so the tests still cover quoting of the shell path.
        let fixture_shell = std::path::Path::new(env!("CARGO_MANIFEST_DIR"))
            .join("tests")
            .join("fixtures")
            .join("login-shell.sh");
        assert!(
            fixture_shell.is_file(),
            "fixture login shell is missing at {}",
            fixture_shell.display()
        );
        std::os::unix::fs::symlink(&fixture_shell, home.path().join("login shell")).unwrap();
        std::fs::write(
            home.path().join(".profile"),
            "export PROFILE_SETTING='profile value'\n",
        )
        .unwrap();
        home
    }

    #[test]
    fn login_capture_ignores_parent_exports_and_preserves_profile_exports() {
        const HOME_KEY: &str = "MJ_TEST_LOGIN_HOME";
        let pollution = [
            "CARGO_TARGET_DIR",
            "RUSTFLAGS",
            "LD_LIBRARY_PATH",
            "PYTHONPATH",
            "VIRTUAL_ENV",
            "NODE_OPTIONS",
            "GIT_DIR",
            "CODEX_HOME",
            "MJ_DEV_RESTART_STALE_DAEMON",
            "ARBITRARY_PARENT_EXPORT",
        ];
        if let Some(home) = std::env::var_os(HOME_KEY) {
            let environment = discover_account(
                account(std::path::Path::new(&home)),
                Duration::from_secs(5),
                None,
            )
            .unwrap();
            for key in pollution {
                assert!(
                    !environment.contains_key(key),
                    "parent export survived: {key}"
                );
            }
            assert_eq!(environment["PROFILE_SETTING"], "profile value");
            assert_eq!(environment["MULTILINE"], "first\nsecond=third");
            assert_eq!(environment["LARGE"].len(), 80_000);
            assert_eq!(environment["USER"], "fixture-user");
            return;
        }
        let home = fixture();
        std::fs::write(home.path().join(".profile"), format!("printf 'startup chatter\\n'\nexport PROFILE_SETTING='profile value'\nexport MULTILINE='first\nsecond=third'\nexport LARGE='{}'\n", "x".repeat(80_000))).unwrap();
        let mut command = CommandSpec::new(
            std::env::current_exe().unwrap().to_str().unwrap(),
            [
                "--exact",
                "login_environment::tests::login_capture_ignores_parent_exports_and_preserves_profile_exports",
                "--nocapture",
            ],
        );
        command
            .env
            .insert(HOME_KEY.into(), home.path().to_str().unwrap().into());
        for key in pollution {
            command.env.insert(key.into(), "parent-only-value".into());
        }
        let output = BoundedProcessExecutor::new(Duration::from_secs(15))
            .execute(&command)
            .unwrap();
        assert_eq!(
            output.status,
            0,
            "{}",
            String::from_utf8_lossy(&output.stderr)
        );
    }

    #[test]
    fn capture_rejects_missing_or_truncated_frames_without_echoing_values() {
        let marker = b"\0marker\0";
        for output in [
            b"secret".as_slice(),
            b"\0marker\0PATH=secret",
            b"\0marker\0secret\0",
            b"\0marker\0=secret\0",
            b"\0marker\0OTHER=secret\0",
        ] {
            let error = parse(output, marker).unwrap_err().to_string();
            assert!(!error.contains("secret"));
        }
        let environment = parse(
            b"greeting\n\0marker\0PATH=/bin\0EMPTY=\0VALUE=a=b\nline\0",
            marker,
        )
        .unwrap();
        assert_eq!(environment["EMPTY"], "");
        assert_eq!(environment["VALUE"], "a=b\nline");
    }

    #[test]
    fn shell_environment_includes_interactive_startup_exports() {
        let home = fixture();
        std::fs::write(
            home.path().join(".shellrc"),
            "export INTERACTIVE_SETTING='from shellrc'\nexport PATH=\"/interactive/bin:$PATH\"\n",
        )
        .unwrap();
        let environment =
            discover_account(account(home.path()), Duration::from_secs(5), None).unwrap();
        assert_eq!(environment["INTERACTIVE_SETTING"], "from shellrc");
        assert!(
            environment["PATH"].starts_with("/interactive/bin:"),
            "{}",
            environment["PATH"]
        );
    }

    // Hard-won: #1684: a session-triggered daemon replacement stopped its login shell on SIGTTIN.
    #[test]
    fn login_capture_restores_the_callers_terminal_after_success_and_failure() {
        use std::os::fd::{AsRawFd, FromRawFd};
        use std::os::unix::process::CommandExt;

        const CHILD: &str = "MJ_TEST_LOGIN_CAPTURE_TERMINAL";
        const TEST: &str = "login_environment::tests::login_capture_restores_the_callers_terminal_after_success_and_failure";
        if std::env::var_os(CHILD).is_some() {
            let terminal = std::fs::File::open("/dev/tty").unwrap();
            let foreground = || unsafe { libc::tcgetpgrp(terminal.as_raw_fd()) };
            assert_eq!(foreground(), unsafe { libc::getpgrp() });
            let home = tempfile::tempdir().unwrap();
            // Bash also accepts the C-shell invocation (login argv[0], script
            // on stdin). Exercise both executor paths without requiring tcsh.
            let stdin_shell = home.path().join("tcsh");
            std::os::unix::fs::symlink("/bin/bash", &stdin_shell).unwrap();
            for shell in [std::path::Path::new("/bin/bash"), &stdin_shell] {
                for cancellable in [false, true] {
                    let account = || Account {
                        user: "fixture-user".into(),
                        home: home.path().into(),
                        shell: shell.into(),
                    };
                    let cancellation = cancellable.then(tokio_util::sync::CancellationToken::new);
                    std::fs::write(
                        home.path().join(".bash_profile"),
                        format!("export LARGE='{}'\n", "x".repeat(80_000)),
                    )
                    .unwrap();
                    let environment =
                        discover_account(account(), Duration::from_secs(5), cancellation.clone())
                            .unwrap();
                    assert_eq!(environment["LARGE"].len(), 80_000);
                    assert_eq!(foreground(), unsafe { libc::getpgrp() });

                    std::fs::write(home.path().join(".bash_profile"), "exit 42\n").unwrap();
                    let error =
                        discover_account(account(), Duration::from_secs(5), cancellation.clone())
                            .unwrap_err();
                    assert!(error.to_string().contains("42"), "{error:#}");
                    assert_eq!(foreground(), unsafe { libc::getpgrp() });

                    if let Some(cancellation) = cancellation {
                        let ready = home.path().join("ready");
                        std::fs::write(
                            home.path().join(".bash_profile"),
                            "echo $$ > \"$HOME/ready\"; sleep 60\n",
                        )
                        .unwrap();
                        let started = Instant::now();
                        let cancel_token = cancellation.clone();
                        let readiness = ready.clone();
                        let cancel = std::thread::spawn(move || {
                            let pid = loop {
                                if let Ok(body) = std::fs::read_to_string(&readiness)
                                    && body.ends_with('\n')
                                    && let Ok(pid) = body.trim().parse::<i32>()
                                {
                                    break pid;
                                }
                                assert!(started.elapsed() < Duration::from_secs(5));
                                std::thread::sleep(Duration::from_millis(5));
                            };
                            cancel_token.cancel();
                            pid
                        });
                        let error =
                            discover_account(account(), Duration::from_secs(5), Some(cancellation))
                                .unwrap_err();
                        let pid = cancel.join().unwrap();
                        assert!(
                            error.to_string().contains("operation cancelled"),
                            "{error:#}"
                        );
                        assert_eq!(foreground(), unsafe { libc::getpgrp() });
                        assert_eq!(unsafe { libc::kill(pid, 0) }, -1);
                        assert_eq!(
                            std::io::Error::last_os_error().raw_os_error(),
                            Some(libc::ESRCH)
                        );
                        std::fs::remove_file(ready).unwrap();
                    }
                }
            }
            return;
        }

        let mut master = -1;
        let mut slave = -1;
        // SAFETY: valid output pointers and default terminal settings.
        assert_eq!(
            unsafe {
                libc::openpty(
                    &mut master,
                    &mut slave,
                    std::ptr::null_mut(),
                    std::ptr::null_mut(),
                    std::ptr::null_mut(),
                )
            },
            0
        );
        // SAFETY: openpty returned two new owned descriptors.
        let master = unsafe { std::fs::File::from_raw_fd(master) };
        let slave = unsafe { std::fs::File::from_raw_fd(slave) };
        let master_fd = master.as_raw_fd();
        let slave_fd = slave.as_raw_fd();
        let mut command = std::process::Command::new(std::env::current_exe().unwrap());
        command
            .args(["--exact", TEST, "--nocapture"])
            .env(CHILD, "1");
        // SAFETY: only async-signal-safe session/terminal syscalls before exec.
        // Keep the PTY off stdio: the real probe captures its output in pipes.
        unsafe {
            command.pre_exec(move || {
                libc::close(master_fd);
                if libc::setsid() < 0 || libc::ioctl(slave_fd, libc::TIOCSCTTY as _, 0) < 0 {
                    return Err(std::io::Error::last_os_error());
                }
                libc::close(slave_fd);
                Ok(())
            });
        }
        let output = mj_core::subprocess::run_with_input(&mut command, b"").unwrap();
        assert!(
            output.status.success(),
            "{}\n{}",
            String::from_utf8_lossy(&output.stdout),
            String::from_utf8_lossy(&output.stderr)
        );
    }

    #[test]
    fn shell_probe_uses_each_shell_familys_login_form() {
        let csh = login_shell_command(std::path::Path::new("/bin/tcsh"), "capture").unwrap();
        assert_eq!(
            csh.command,
            CommandSpec::new("/bin/tcsh", ["-i", "-s"])
                .arg0("-tcsh")
                .purpose("initialize target shell environment")
        );
        assert!(csh.script_on_stdin);

        let posix = login_shell_command(std::path::Path::new("/bin/zsh"), "capture").unwrap();
        assert_eq!(
            posix.command,
            CommandSpec::new("/bin/zsh", ["-l", "-i", "-c", "capture"])
                .purpose("initialize target shell environment")
        );
        assert!(!posix.script_on_stdin);
    }

    // Hard-won: 27b534a5: tcsh rejected the probe's POSIX -l option before it ran any startup file
    // Hard-won: 90fe3a484: tcsh left prompt unset during .cshrc when the probe used -i -c
    #[test]
    fn csh_login_probe_uses_login_argv0_and_reads_csh_startup_files() {
        let shell = std::env::var_os("MJ_TEST_CSH")
            .map(std::path::PathBuf::from)
            .or_else(|| {
                ["/bin/csh", "/bin/tcsh", "/usr/bin/csh", "/usr/bin/tcsh"]
                    .into_iter()
                    .map(std::path::PathBuf::from)
                    .find(|path| path.is_file())
            });
        let Some(shell) = shell else {
            return;
        };
        let home = tempfile::tempdir().unwrap();
        std::fs::write(
            home.path().join(".cshrc"),
            "if ( $?prompt ) then\n\
             setenv CSH_RC_SETTING from-cshrc\n\
             else\n\
             setenv CSH_RC_SETTING prompt-not-set\n\
             endif\n",
        )
        .unwrap();
        std::fs::write(
            home.path().join(".login"),
            "setenv CSH_LOGIN_SETTING from-login\n",
        )
        .unwrap();
        let environment = discover_account(
            Account {
                user: "fixture-user".into(),
                home: home.path().into(),
                shell,
            },
            Duration::from_secs(5),
            None,
        )
        .unwrap();
        assert_eq!(environment["CSH_RC_SETTING"], "from-cshrc");
        assert_eq!(environment["CSH_LOGIN_SETTING"], "from-login");
    }

    #[test]
    fn failed_login_never_returns_an_ambient_environment() {
        let home = fixture();
        std::fs::write(home.path().join(".profile"), "echo secret >&2\nexit 42\n").unwrap();
        // The deadline was raised to 600 seconds for an intermittent failure
        // that was really ETXTBSY on the written fixture shell, not a timeout.
        let error = discover_account(account(home.path()), Duration::from_secs(5), None)
            .unwrap_err()
            .to_string();
        assert!(error.contains("42"), "{error}");
        assert!(!error.contains("secret"));
    }

    #[test]
    fn capture_deadline_includes_descendants_holding_output_pipes() {
        let home = fixture();
        std::fs::write(
            home.path().join(".profile"),
            "sleep 60 &\nprintf '%s' \"$!\" > \"$HOME/child.pid\"\nexit 0\n",
        )
        .unwrap();
        let started = Instant::now();
        let error =
            discover_account(account(home.path()), Duration::from_millis(250), None).unwrap_err();
        assert!(error.to_string().contains("timed out"), "{error:#}");
        assert!(started.elapsed() < Duration::from_secs(3));
    }
}
