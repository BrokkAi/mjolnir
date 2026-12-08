//! Credential-slot ownership shared by sync and quota refreshers.

use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex};
use std::time::{Duration, SystemTime};

use anyhow::{Context, Result, bail};

use super::refresh_machine::{
    InstallOutcome, InstallPolicy, LockSpec, LockStep, LockWait, NativeLocking, install_outcome,
    lock_slot,
};
#[cfg(test)]
use super::refresh_machine::{KIMI_LOCK_STALE_AFTER, KIMI_LOCK_WAIT};
use super::{
    CredentialSnapshot, read_credential_file, refuse_symlinked_token, stage_credential_file,
    validate_credential_payload,
};
use crate::config::HarnessKind;
use crate::file_lock::FileLock;

/// Shared Claude lock-acquisition budget, also included in quota query timeouts.
pub const CLAUDE_REFRESH_LOCK_WAIT: Duration = Duration::from_secs(10);

/// Owns the destination's native refresh locks, or Mjolnir's sidecar lock.
/// Codex processes outside Mjolnir do not participate in its sidecar protocol.
pub struct CredentialWriteGuard {
    _directories: Vec<OAuthRefreshLock>,
    _file: Option<FileLock>,
}

impl CredentialWriteGuard {
    pub async fn acquire(kind: HarnessKind, marker: &Path) -> Result<Self> {
        Self::acquire_within(kind, marker, CLAUDE_REFRESH_LOCK_WAIT).await
    }

    /// [`CredentialWriteGuard::acquire`] with `claude_wait` as the budget for
    /// Claude's native locks. Other harnesses keep their own budgets.
    pub async fn acquire_within(
        kind: HarnessKind,
        marker: &Path,
        claude_wait: Duration,
    ) -> Result<Self> {
        let spec = slot_of(kind, marker).await?;
        let mut guard = Self {
            _directories: Vec::new(),
            _file: None,
        };
        let deadline = tokio::time::Instant::now() + claude_wait;
        for step in &spec.steps {
            match step {
                LockStep::Directory {
                    path,
                    wait,
                    stale_after,
                    heartbeat,
                    sentinel,
                } => {
                    if let Some(sentinel) = sentinel {
                        prepare_directory_lock(sentinel).await?;
                    }
                    let wait = match wait {
                        LockWait::Within(wait) => *wait,
                        LockWait::Shared => {
                            deadline.saturating_duration_since(tokio::time::Instant::now())
                        }
                        LockWait::Unbounded => bail!("a directory lock waits a bounded time"),
                    };
                    guard._directories.push(
                        OAuthRefreshLock::acquire(path.clone(), wait, *stale_after, *heartbeat)
                            .await?,
                    );
                }
                LockStep::OsFile { path, wait } => {
                    let wait = match wait {
                        LockWait::Unbounded => None,
                        LockWait::Within(wait) => Some(*wait),
                        LockWait::Shared => Some(claude_wait),
                    };
                    guard._file = Some(acquire_file_lock(path.clone(), wait).await?);
                }
            }
        }
        Ok(guard)
    }
}

/// The locks of the slot whose credential file is `marker`.
async fn slot_of(kind: HarnessKind, marker: &Path) -> Result<LockSpec> {
    let marker = marker.to_owned();
    crate::runtime::spawn_blocking(move || -> Result<_> {
        let parent = marker.parent().context("credential marker has no parent")?;
        std::fs::create_dir_all(parent)?;
        let parent = std::fs::canonicalize(parent).context("resolve credential home")?;
        lock_slot(kind, &parent)
    })
    .await
    .context("resolve credential slot task")?
}

/// The commit lock a harness takes next to its own credential file, as the
/// path and how long the harness waits for it. Mjolnir takes it for one
/// read-compare-write: its write is then excluded from the harness's own
/// commit, which gives up after that bound and drops the login it just
/// obtained. The holder must do no I/O to another process or the network, and
/// wait in no queue, while it holds it, so it is taken by
/// [`acquire_commit_lock`] inside the blocking work, not before the work is
/// queued. `None` for a harness that has no such lock.
async fn commit_lock_of(kind: HarnessKind, marker: &Path) -> Result<Option<(PathBuf, Duration)>> {
    Ok(match slot_of(kind, marker).await?.native {
        NativeLocking::CommitOnly { lock, wait } => Some((lock, wait)),
        NativeLocking::None | NativeLocking::SameLocks => None,
    })
}

/// Take the harness's commit lock, waiting as the harness does (it polls every
/// 10 ms). Runs on the thread that does the write.
fn acquire_commit_lock(lock: &Path, wait: Duration) -> Result<FileLock> {
    let file = std::fs::OpenOptions::new()
        .create(true)
        .truncate(false)
        .write(true)
        .open(lock)
        .with_context(|| format!("open credential commit lock {}", lock.display()))?;
    let deadline = std::time::Instant::now() + wait;
    loop {
        match file.try_lock() {
            Ok(()) => return Ok(FileLock::new(file)),
            Err(std::fs::TryLockError::WouldBlock) => {
                if std::time::Instant::now() >= deadline {
                    bail!(
                        "timed out waiting for credential commit lock {}",
                        lock.display()
                    );
                }
                std::thread::sleep(Duration::from_millis(10));
            }
            Err(std::fs::TryLockError::Error(error)) => {
                return Err(error)
                    .with_context(|| format!("lock credential commit {}", lock.display()));
            }
        }
    }
}

/// The snapshot actually retained by the destination after convergence.
pub struct CredentialInstall {
    pub snapshot: CredentialSnapshot,
    pub installed: bool,
}

/// Install a copy into the profile's own login, only when it is newer and does
/// not lose the refresh token the current one holds.
pub async fn install_credentials_if_newer(
    kind: HarnessKind,
    path: &Path,
    bytes: &[u8],
) -> Result<CredentialInstall> {
    install_credentials(kind, path, bytes, InstallPolicy::Canonical).await
}

/// Install a delivered copy into a harness's own credential file: newer
/// copies replace it, and so does a same-expiry copy without a refresh token.
/// A worker applies this to the controller's pushes.
pub async fn install_session_credentials(
    kind: HarnessKind,
    path: &Path,
    bytes: &[u8],
) -> Result<CredentialInstall> {
    install_credentials(kind, path, bytes, InstallPolicy::SessionCopy).await
}

async fn install_credentials(
    kind: HarnessKind,
    path: &Path,
    bytes: &[u8],
    policy: InstallPolicy,
) -> Result<CredentialInstall> {
    validate_credential_payload(kind, bytes)?;
    let guard = CredentialWriteGuard::acquire(kind, path).await?;
    let commit_lock = commit_lock_of(kind, path).await?;
    let path = path.to_owned();
    let bytes = bytes.to_owned();
    crate::runtime::spawn_blocking(move || {
        // Blocking writes cannot be cancelled: ownership follows the write.
        let _guard = guard;
        refuse_symlinked_token("credential", &path)?;
        // The slow part comes first, outside the lock: write and flush the
        // replacement beside the file. A stalled disk must not hold the
        // harness's commit lock past its bound.
        let staged = stage_credential_file(kind, &path, &bytes)?;
        let incoming = CredentialSnapshot::of(kind, &bytes);
        let outcome: Result<PathBuf, CredentialSnapshot> = {
            // Taken here, after this work left its queue, and held for the
            // read, the comparison and the rename only: the harness's own
            // commit never waits on Mjolnir's queue or its disk.
            let _commit_lock = commit_lock
                .map(|(lock, wait)| acquire_commit_lock(&lock, wait))
                .transpose()?;
            let (current, current_bytes) = read_credential_file(kind, &path)?;
            if install_outcome(
                policy,
                kind,
                (&current, &current_bytes),
                (&incoming, &bytes),
            ) == InstallOutcome::Replace
            {
                Ok(staged.commit()?)
            } else {
                // Dropping the staged file removes it.
                drop(staged);
                Err(current)
            }
        };
        match outcome {
            Ok(parent) => {
                // Flushing the rename is the other slow part: after the lock.
                // A crash before it may lose the rename, which keeps the old
                // login, and the next pass installs again.
                crate::config::sync_directory(&parent)?;
                Ok(CredentialInstall {
                    snapshot: incoming,
                    installed: true,
                })
            }
            Err(current) => Ok(CredentialInstall {
                snapshot: current,
                installed: false,
            }),
        }
    })
    .await
    .context("install credential task")?
}

async fn acquire_file_lock(path: PathBuf, wait: Option<Duration>) -> Result<FileLock> {
    let open_path = path.clone();
    let file = crate::runtime::spawn_blocking(move || {
        std::fs::OpenOptions::new()
            .create(true)
            .truncate(false)
            .write(true)
            .open(open_path)
    })
    .await
    .context("open credential lock task")?
    .with_context(|| format!("open credential lock {}", path.display()))?;
    let deadline = wait.map(|wait| tokio::time::Instant::now() + wait);
    loop {
        match file.try_lock() {
            Ok(()) => return Ok(FileLock::new(file)),
            Err(std::fs::TryLockError::WouldBlock) => {
                if deadline.is_some_and(|deadline| tokio::time::Instant::now() >= deadline) {
                    bail!("timed out waiting for credential lock {}", path.display());
                }
                tokio::time::sleep(Duration::from_millis(100)).await;
            }
            Err(std::fs::TryLockError::Error(error)) => {
                return Err(error).with_context(|| format!("lock credential {}", path.display()));
            }
        }
    }
}

/// Create what a directory lock needs before it can be taken: proper-lockfile
/// requires the sentinel to exist.
async fn prepare_directory_lock(sentinel: &Path) -> Result<()> {
    if let Some(parent) = sentinel.parent() {
        tokio::fs::create_dir_all(parent)
            .await
            .context("prepare OAuth lock directory")?;
    }
    tokio::fs::OpenOptions::new()
        .create(true)
        .append(true)
        .open(sentinel)
        .await
        .context("prepare OAuth lock sentinel")?;
    Ok(())
}

#[cfg(test)]
async fn acquire_kimi_lock(home: &Path, wait: Duration) -> Result<OAuthRefreshLock> {
    let spec = lock_slot(HarnessKind::Kimi, &home.join("credentials"))?;
    let Some(LockStep::Directory {
        path,
        stale_after,
        heartbeat,
        sentinel,
        ..
    }) = spec.steps.first()
    else {
        bail!("Kimi has a directory lock");
    };
    if let Some(sentinel) = sentinel {
        prepare_directory_lock(sentinel).await?;
    }
    OAuthRefreshLock::acquire(path.clone(), wait, *stale_after, *heartbeat).await
}

pub(crate) struct OAuthRefreshLock {
    // Serialize heartbeat and release so an in-flight beat cannot touch a
    // directory acquired by the next owner after our release.
    path: Arc<Mutex<Option<PathBuf>>>,
    heartbeat: tokio::task::JoinHandle<()>,
}

impl OAuthRefreshLock {
    pub(crate) async fn acquire(
        path: PathBuf,
        wait: Duration,
        stale_after: Duration,
        heartbeat_interval: Duration,
    ) -> Result<Self> {
        let deadline = tokio::time::Instant::now() + wait;
        loop {
            let attempt_path = path.clone();
            let runtime = tokio::runtime::Handle::current();
            // Create the lease and its Rust owner in one blocking operation.
            // Cancelling the waiter drops that owner instead of orphaning a
            // directory created by an already-running filesystem operation.
            let attempt = crate::runtime::spawn_blocking(move || -> std::io::Result<Self> {
                std::fs::create_dir(&attempt_path)?;
                let path = Arc::new(Mutex::new(Some(attempt_path)));
                let heartbeat_path = path.clone();
                let heartbeat = runtime.spawn(async move {
                    loop {
                        tokio::time::sleep(heartbeat_interval).await;
                        let heartbeat_path = heartbeat_path.clone();
                        match crate::runtime::spawn_blocking(move || {
                            let held = heartbeat_path.lock().unwrap();
                            let Some(path) = held.as_ref() else { return false };
                            if let Err(error) = touch(path, SystemTime::now()) {
                                tracing::warn!(path = %path.display(), %error, "heartbeat OAuth refresh lock");
                            }
                            true
                        }).await {
                            Ok(true) => {},
                            Ok(false) => break,
                            Err(error) => {
                                tracing::warn!(%error, "OAuth refresh heartbeat task failed");
                                break;
                            }
                        }
                    }
                });
                Ok(Self { path, heartbeat })
            }).await.context("acquire OAuth refresh lock task")?;
            match attempt {
                Ok(guard) => return Ok(guard),
                Err(error) if error.kind() == std::io::ErrorKind::AlreadyExists => {
                    if tokio::time::Instant::now() >= deadline {
                        bail!(
                            "timed out waiting for OAuth refresh lock {}",
                            path.display()
                        );
                    }
                    if !break_stale_lock(&path, stale_after).await {
                        tokio::time::sleep(Duration::from_millis(100)).await;
                    }
                }
                Err(error) => return Err(error).context("acquire OAuth refresh lock"),
            }
        }
    }
}

impl Drop for OAuthRefreshLock {
    fn drop(&mut self) {
        self.heartbeat.abort();
        if let Some(path) = self.path.lock().unwrap().take() {
            match std::fs::remove_dir(&path) {
                Ok(()) => {}
                Err(error) if error.kind() == std::io::ErrorKind::NotFound => {}
                Err(error) => {
                    tracing::warn!(path = %path.display(), %error, "release OAuth refresh lock")
                }
            }
        }
    }
}

pub(crate) fn mtime(path: &Path) -> std::io::Result<Option<SystemTime>> {
    match std::fs::metadata(path) {
        Ok(metadata) => metadata.modified().map(Some),
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => Ok(None),
        Err(error) => Err(error),
    }
}

pub(crate) fn touch(path: &Path, modified: SystemTime) -> std::io::Result<()> {
    let mut options = std::fs::OpenOptions::new();
    options.read(true);
    #[cfg(windows)]
    {
        use std::os::windows::fs::OpenOptionsExt;
        const FILE_FLAG_BACKUP_SEMANTICS: u32 = 0x0200_0000;
        options.custom_flags(FILE_FLAG_BACKUP_SEMANTICS);
    }
    options
        .open(path)?
        .set_times(std::fs::FileTimes::new().set_modified(modified))
}

async fn break_stale_lock(path: &Path, stale_after: Duration) -> bool {
    let modified = match mtime(path) {
        Ok(Some(modified)) => modified,
        Ok(None) => return true,
        Err(error) => {
            tracing::warn!(path = %path.display(), %error, "inspect OAuth refresh lock");
            return false;
        }
    };
    // proper-lockfile can round its writes into the future.
    let Some(age) = SystemTime::now()
        .duration_since(modified)
        .ok()
        .filter(|age| *age >= stale_after)
    else {
        return false;
    };
    match tokio::fs::remove_dir(path).await {
        Ok(()) => {
            tracing::warn!(path = %path.display(), age_seconds = age.as_secs(), "removed an abandoned OAuth refresh lock");
            true
        }
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => true,
        Err(error) => {
            tracing::warn!(path = %path.display(), %error, "remove stale OAuth refresh lock");
            false
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    /// Backdate the lock directory the way a holder that stopped heartbeating
    /// leaves it behind.
    fn age_kimi_lock(path: &Path, age: Duration) {
        touch(path, SystemTime::now() - age).expect("backdate lock directory");
    }

    #[tokio::test]
    #[cfg_attr(windows, ignore = "#1299: Windows file locking and directory times")]
    async fn a_kimi_refresh_lock_left_by_a_crashed_holder_is_broken_and_reacquired() {
        let home = tempfile::tempdir().unwrap();
        let lock = home.path().join("oauth/kimi-code.lock");
        std::fs::create_dir_all(&lock).unwrap();
        age_kimi_lock(&lock, KIMI_LOCK_STALE_AFTER + Duration::from_secs(60));

        let started = std::time::Instant::now();
        let held = acquire_kimi_lock(home.path(), Duration::from_secs(10))
            .await
            .expect("an orphaned lock must not block a refresh");
        let waited = started.elapsed();

        assert!(
            waited < Duration::from_secs(5),
            "acquisition waited {waited:?}"
        );
        drop(held);
        assert!(!lock.exists(), "the released lock must be gone");
    }

    #[tokio::test]
    async fn a_heartbeating_kimi_refresh_lock_is_not_broken_by_a_waiter() {
        let home = tempfile::tempdir().unwrap();
        let lock = home.path().join("oauth/kimi-code.lock");
        std::fs::create_dir_all(&lock).unwrap();

        let error = acquire_kimi_lock(home.path(), Duration::from_millis(600))
            .await
            .err()
            .expect("a lock with a live holder must be waited out, not stolen");

        assert!(
            error.to_string().contains("kimi-code.lock"),
            "the timeout must name the lock: {error}"
        );
        assert!(lock.exists(), "a live holder's lock must survive a waiter");
    }

    /// The Kimi Code CLI breaks a lock whose modification time is more than
    /// five seconds old, so Mjolnir's beats have to be frequent enough that a
    /// stalled heartbeat task still cannot cost it a live lock.
    #[tokio::test]
    #[cfg_attr(windows, ignore = "#1299: Windows file locking and directory times")]
    async fn a_held_kimi_lock_republishes_its_mtime_several_times_per_cli_break_window() {
        let home = tempfile::tempdir().unwrap();
        let held = acquire_kimi_lock(home.path(), KIMI_LOCK_WAIT)
            .await
            .unwrap();
        let lock = home.path().join("oauth/kimi-code.lock");

        // Half the peer's break window: two beats have to land inside it, so
        // Mjolnir publishes at least four times per window and can miss several in
        // a row and still hold the lock.
        const KIMI_CLI_LOCK_STALE_AFTER: Duration = Duration::from_secs(5);
        let watched = KIMI_CLI_LOCK_STALE_AFTER / 2;
        let deadline = tokio::time::Instant::now() + watched;
        let mut published = vec![mtime(&lock).unwrap().expect("the created lock")];
        while tokio::time::Instant::now() < deadline {
            tokio::time::sleep(Duration::from_millis(50)).await;
            let observed = mtime(&lock).unwrap().expect("a held lock");
            if published.last() != Some(&observed) {
                published.push(observed);
            }
            assert_eq!(
                std::fs::read_dir(&lock).unwrap().count(),
                0,
                "the CLI releases this lock with a plain rmdir, so it must stay empty"
            );
        }

        assert!(
            published.len() >= 3,
            "the lock's modification time moved {} times in {watched:?}; the Kimi Code CLI breaks a lock after {KIMI_CLI_LOCK_STALE_AFTER:?} without a beat",
            published.len() - 1
        );
        drop(held);
    }

    // Child entry point for cross-process OS-lock compatibility and cancellation.
    #[test]
    fn credential_lock_peer() {
        let Some(root) = std::env::var_os("MJ_CREDENTIAL_LOCK_PEER") else {
            return;
        };
        let root = PathBuf::from(root);
        let lock_name = std::env::var("MJ_CREDENTIAL_LOCK_NAME").unwrap();
        let file = std::fs::OpenOptions::new()
            .create(true)
            .truncate(false)
            .write(true)
            .open(root.join(lock_name))
            .unwrap();
        file.lock().unwrap();
        let _lock = FileLock::new(file);
        std::fs::write(root.join("ready"), b"ready").unwrap();
        let deadline = std::time::Instant::now() + Duration::from_secs(15);
        while !root.join("release").exists() {
            assert!(
                std::time::Instant::now() < deadline,
                "parent did not release peer"
            );
            std::thread::sleep(Duration::from_millis(10));
        }
        std::fs::copy(root.join("refreshed.json"), root.join("auth.json")).unwrap();
    }

    // Hard-won: #1485: sync overwrote credentials refreshed while it waited.
    #[tokio::test]
    async fn destination_lock_rereads_after_process_refresh_and_cancelled_waiter() {
        for (kind, lock_name, incoming, refreshed) in [
            (
                HarnessKind::Codex,
                ".mj-auth.lock",
                r#"{"last_refresh":"2026-01-01T00:00:00Z"}"#,
                r#"{"last_refresh":"2026-02-01T00:00:00Z"}"#,
            ),
            (
                HarnessKind::Muse,
                ".auth.json.lock",
                r#"{"providers":{"meta":{"expires_at":100}}}"#,
                r#"{"providers":{"meta":{"expires_at":200}}}"#,
            ),
        ] {
            let root = tempfile::tempdir().unwrap();
            std::fs::write(root.path().join("refreshed.json"), refreshed).unwrap();
            let child_root = root.path().to_owned();
            let child = crate::runtime::spawn_blocking(move || {
                crate::subprocess::run_capturing_stdout(
                    std::process::Command::new(std::env::current_exe().unwrap())
                        .args([
                            "--exact",
                            "credentials::locking::tests::credential_lock_peer",
                            "--nocapture",
                        ])
                        .env("MJ_CREDENTIAL_LOCK_PEER", child_root)
                        .env("MJ_CREDENTIAL_LOCK_NAME", lock_name),
                )
                .unwrap()
            });
            tokio::time::timeout(Duration::from_secs(10), async {
                while !root.path().join("ready").exists() {
                    assert!(
                        !child.is_finished(),
                        "lock peer exited before acquiring lock"
                    );
                    tokio::time::sleep(Duration::from_millis(10)).await;
                }
            })
            .await
            .unwrap();
            let marker = root.path().join("auth.json");
            let cancelled_marker = marker.clone();
            let mut cancelled = crate::runtime::spawn(async move {
                CredentialWriteGuard::acquire(kind, &cancelled_marker).await
            });
            assert!(
                tokio::time::timeout(Duration::from_millis(150), &mut cancelled)
                    .await
                    .is_err()
            );
            cancelled.abort();
            assert!(matches!(cancelled.await, Err(error) if error.is_cancelled()));
            let other = tempfile::tempdir().unwrap();
            let independent = tokio::time::timeout(
                Duration::from_secs(2),
                CredentialWriteGuard::acquire(kind, &other.path().join("auth.json")),
            )
            .await
            .unwrap()
            .unwrap();
            drop(independent);
            let install_marker = marker.clone();
            let mut install = crate::runtime::spawn(async move {
                install_credentials_if_newer(kind, &install_marker, incoming.as_bytes())
                    .await
                    .unwrap()
            });
            assert!(
                tokio::time::timeout(Duration::from_millis(150), &mut install)
                    .await
                    .is_err()
            );
            std::fs::write(root.path().join("release"), b"release").unwrap();
            let output = child.await.unwrap();
            assert!(
                output.status.success(),
                "{}",
                String::from_utf8_lossy(&output.stdout)
            );
            let result = tokio::time::timeout(Duration::from_secs(5), install)
                .await
                .unwrap()
                .unwrap();
            assert!(!result.installed);
            assert_eq!(
                result.snapshot,
                CredentialSnapshot::of(kind, refreshed.as_bytes())
            );
            assert_eq!(std::fs::read(marker).unwrap(), refreshed.as_bytes());
        }
    }

    /// Codex commits `auth.json` under `auth.json.lock`, next to the file, and
    /// gives up after 5 s. A Mjolnir install waits for it, holds it only for
    /// its read-compare-write, and lets go of it when done. Other harnesses
    /// have no such lock, and none is created for them.
    #[tokio::test]
    async fn a_codex_install_takes_the_harness_commit_lock_only_around_its_write() {
        let home = tempfile::tempdir().unwrap();
        let marker = home.path().join("auth.json");
        let commit_lock = home.path().join("auth.json.lock");
        let held = std::fs::OpenOptions::new()
            .create(true)
            .truncate(false)
            .write(true)
            .open(&commit_lock)
            .unwrap();
        held.lock().unwrap();
        let incoming = br#"{"last_refresh":"2026-01-01T00:00:00Z"}"#;
        let install_marker = marker.clone();
        let mut install = crate::runtime::spawn(async move {
            install_credentials_if_newer(HarnessKind::Codex, &install_marker, incoming)
                .await
                .unwrap()
        });
        assert!(
            tokio::time::timeout(Duration::from_millis(300), &mut install)
                .await
                .is_err(),
            "the install must wait for the harness's commit lock"
        );
        assert!(
            !marker.exists(),
            "nothing is written under a held commit lock"
        );
        // The replacement was written and flushed before the lock: what waits
        // for the lock is the rename.
        let staged = |directory: &Path| {
            std::fs::read_dir(directory)
                .unwrap()
                .filter_map(Result::ok)
                .filter(|entry| entry.file_name().to_string_lossy().ends_with(".tmp"))
                .count()
        };
        assert_eq!(
            staged(home.path()),
            1,
            "the replacement is staged outside the lock"
        );
        held.unlock().unwrap();
        let result = tokio::time::timeout(Duration::from_secs(5), install)
            .await
            .unwrap()
            .unwrap();
        assert!(result.installed);
        assert_eq!(staged(home.path()), 0, "no staged file is left behind");
        let after = std::fs::OpenOptions::new()
            .write(true)
            .open(&commit_lock)
            .unwrap();
        after
            .try_lock()
            .expect("the commit lock is released once the install returns");

        let other = tempfile::tempdir().unwrap();
        install_credentials_if_newer(
            HarnessKind::Kimi,
            &other.path().join("credentials/kimi-code.json"),
            br#"{"access_token":"a","refresh_token":"r","expires_at":1}"#,
        )
        .await
        .unwrap();
        assert!(!other.path().join("credentials/auth.json.lock").exists());
    }

    // Hard-won: #1485: aliases must share the same credential-slot owner.
    #[cfg(unix)]
    #[tokio::test]
    async fn home_aliases_contend_without_replacing_auth_symlinks() {
        let root = tempfile::tempdir().unwrap();
        let home = root.path().join("home");
        std::fs::create_dir(&home).unwrap();
        let alias = root.path().join("alias");
        std::os::unix::fs::symlink(&home, &alias).unwrap();
        let held = CredentialWriteGuard::acquire(HarnessKind::Codex, &home.join("auth.json"))
            .await
            .unwrap();
        assert!(
            tokio::time::timeout(
                Duration::from_millis(150),
                CredentialWriteGuard::acquire(HarnessKind::Codex, &alias.join("auth.json"))
            )
            .await
            .is_err()
        );
        drop(held);
        let target = root.path().join("target.json");
        std::os::unix::fs::symlink(&target, home.join("auth.json")).unwrap();
        let earlier = br#"{"last_refresh":"2026-01-01T00:00:00Z"}"#.as_slice();
        let later = br#"{"last_refresh":"2026-02-01T00:00:00Z"}"#.as_slice();
        let unknown = b"{}".as_slice();
        // Refuse the linked destination before reading, regardless of whether
        // freshness would select a write, equality, retention, or no decision.
        for (existing, incoming) in [
            (unknown, earlier),
            (earlier, earlier),
            (later, earlier),
            (unknown, unknown),
        ] {
            std::fs::write(&target, existing).unwrap();
            let error = install_credentials_if_newer(
                HarnessKind::Codex,
                &alias.join("auth.json"),
                incoming,
            )
            .await
            .err()
            .unwrap();
            assert!(error.to_string().contains("symbolic link"));
            assert_eq!(std::fs::read(&target).unwrap(), existing);
            assert!(
                std::fs::symlink_metadata(home.join("auth.json"))
                    .unwrap()
                    .file_type()
                    .is_symlink()
            );
        }
    }
}
