//! MiniMax Code's paired file credential store.
use anyhow::{Context, Result, bail, ensure};
use base64::{Engine as _, engine::general_purpose::URL_SAFE_NO_PAD};
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use std::path::{Path, PathBuf};
use std::sync::{Arc, Condvar, Mutex};
use std::time::{Duration, Instant, SystemTime};

/// The state file mcode pairs with its `auth.json` record store.
pub const AUTH_STATE_FILE: &str = "auth/prod/en/mcode-public/auth-state.json";

/// mcode 0.8.2 uses proper-lockfile on auth.lock, with 30s stale and 15s update.
pub(super) struct Lock {
    path: PathBuf,
    stop: Arc<(Mutex<bool>, Condvar)>,
    heartbeat: Option<std::thread::JoinHandle<()>>,
    expected: Arc<Mutex<Option<SystemTime>>>,
}
impl Lock {
    pub(super) fn acquire(marker: &Path) -> Result<Self> {
        let directory = marker
            .parent()
            .context("mcode credential has no namespace")?;
        crate::config::create_owner_only_directory(directory)?;
        let sentinel = directory.join("auth.lock");
        super::refuse_symlinked_token("mcode lock", &sentinel)?;
        let mut options = std::fs::OpenOptions::new();
        options.create(true).append(true);
        #[cfg(unix)]
        {
            use std::os::unix::fs::OpenOptionsExt;
            options
                .mode(0o600)
                .custom_flags(libc::O_NOFOLLOW | libc::O_NONBLOCK);
        }
        let sentinel_file = options.open(&sentinel)?;
        ensure!(
            sentinel_file.metadata()?.is_file(),
            "mcode lock sentinel is not a regular file"
        );
        drop(sentinel_file);
        let path = directory.join("auth.lock.lock");
        let deadline = Instant::now() + Duration::from_secs(30);
        loop {
            match std::fs::create_dir(&path) {
                Ok(()) => break,
                Err(e) if e.kind() == std::io::ErrorKind::AlreadyExists => {
                    if let Ok(modified) = std::fs::metadata(&path).and_then(|m| m.modified())
                        && SystemTime::now()
                            .duration_since(modified)
                            .is_ok_and(|age| age > Duration::from_secs(30))
                    {
                        match std::fs::remove_dir(&path) {
                            Ok(()) => continue,
                            Err(e) if e.kind() == std::io::ErrorKind::NotFound => continue,
                            Err(e) => return Err(e).context("remove stale mcode lock"),
                        }
                    }
                    if Instant::now() >= deadline {
                        bail!("timed out waiting for mcode auth lock {}", path.display());
                    }
                    std::thread::sleep(Duration::from_millis(100));
                }
                Err(e) => return Err(e).context("acquire mcode auth lock"),
            }
        }
        let modified = match std::fs::metadata(&path).and_then(|metadata| metadata.modified()) {
            Ok(modified) => modified,
            Err(error) => {
                if let Err(cleanup) = std::fs::remove_dir(&path) {
                    tracing::warn!(%cleanup, "release mcode lock after metadata failure");
                }
                return Err(error).context("inspect acquired mcode lock");
            }
        };
        let expected = Arc::new(Mutex::new(Some(modified)));
        let beat_expected = expected.clone();
        let stop = Arc::new((Mutex::new(false), Condvar::new()));
        let wake = stop.clone();
        let lease = path.clone();
        let heartbeat = std::thread::Builder::new()
            .name("mcode-auth-lock".into())
            .spawn(move || {
                let (mutex, condvar) = &*wake;
                let mut stopped = mutex.lock().unwrap();
                loop {
                    // `Drop` may have stopped the lock before this thread
                    // first took the mutex; its notification is then gone.
                    if *stopped {
                        break;
                    }
                    let (next, _) = condvar
                        .wait_timeout(stopped, Duration::from_secs(15))
                        .unwrap();
                    stopped = next;
                    if *stopped {
                        break;
                    }
                    let mut expected = beat_expected.lock().unwrap();
                    if expected.is_none()
                        || std::fs::metadata(&lease).and_then(|m| m.modified()).ok() != *expected
                    {
                        tracing::warn!("mcode auth lock was compromised");
                        *expected = None;
                        break;
                    }
                    if let Err(error) = super::locking::touch(&lease, SystemTime::now()) {
                        tracing::warn!(%error, "mcode auth lock heartbeat failed");
                        *expected = None;
                        break;
                    }
                    *expected = std::fs::metadata(&lease).and_then(|m| m.modified()).ok();
                    if expected.is_none() {
                        tracing::warn!("mcode auth lock metadata disappeared");
                        break;
                    }
                }
            });
        let heartbeat = match heartbeat {
            Ok(heartbeat) => heartbeat,
            Err(error) => {
                if let Err(cleanup) = std::fs::remove_dir(&path) {
                    tracing::warn!(%cleanup, "release mcode lock after heartbeat failure");
                }
                return Err(error).context("start mcode lock heartbeat");
            }
        };
        Ok(Self {
            path,
            stop,
            heartbeat: Some(heartbeat),
            expected,
        })
    }
    pub(super) fn check(&self) -> Result<()> {
        let expected = self.expected.lock().unwrap();
        if expected.is_none()
            || std::fs::metadata(&self.path)
                .and_then(|m| m.modified())
                .ok()
                != *expected
        {
            bail!("mcode auth lock was compromised");
        }
        Ok(())
    }
}
impl Drop for Lock {
    fn drop(&mut self) {
        let (mutex, condvar) = &*self.stop;
        *mutex.lock().unwrap() = true;
        condvar.notify_one();
        if let Some(heartbeat) = self.heartbeat.take()
            && heartbeat.join().is_err()
        {
            tracing::warn!("mcode lock heartbeat panicked");
        }
        if self.check().is_ok()
            && let Err(e) = std::fs::remove_dir(&self.path)
        {
            tracing::warn!(error = %e, "release mcode auth lock");
        }
    }
}

fn record_key(path: &Path) -> Result<String> {
    let namespace = path.parent().context("missing mcode namespace")?;
    let region = namespace
        .parent()
        .and_then(Path::file_name)
        .and_then(|v| v.to_str())
        .context("missing mcode region")?;
    let environment = namespace
        .parent()
        .and_then(Path::parent)
        .and_then(Path::file_name)
        .and_then(|v| v.to_str())
        .context("missing mcode environment")?;
    let auth = namespace
        .parent()
        .and_then(Path::parent)
        .and_then(Path::parent)
        .context("missing mcode auth directory")?;
    let auth = if auth.is_absolute() {
        auth.to_path_buf()
    } else {
        std::env::current_dir()?.join(auth)
    };
    let auth = crate::target_path::normalize(&auth);
    let auth = auth.to_str().context("mcode auth path is not UTF-8")?;
    let hash = Sha256::digest(format!("{auth}\0mcode-public").as_bytes());
    Ok(format!(
        "com.minimax.mcode.oauth.{environment}.{region}\0{}",
        URL_SAFE_NO_PAD.encode(hash)
    ))
}

pub(super) fn read_locked(path: &Path) -> Result<Option<Vec<u8>>> {
    let bytes = match std::fs::read(path) {
        Ok(bytes) => bytes,
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => {
            if path.with_file_name("auth-state.json").try_exists()? {
                bail!("mcode credential state is not ready");
            }
            return Ok(None);
        }
        Err(e) => return Err(e.into()),
    };
    let payload: Value = serde_json::from_slice(&bytes).context("parse mcode credentials")?;
    ensure!(
        payload.get("schemaVersion").and_then(Value::as_u64) == Some(1),
        "invalid mcode credential store"
    );
    // Every reader and writer holds mcode's lock, so a store without a state
    // is a write or staged copy interrupted between its two renames (mcode itself writes the
    // state first). Report it absent so the next install replaces it.
    let state: Value = match std::fs::read(path.with_file_name("auth-state.json")) {
        Ok(state) => serde_json::from_slice(&state).context("parse mcode auth state")?,
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => return Ok(None),
        Err(error) => return Err(error.into()),
    };
    let key = record_key(path)?;
    let token = payload
        .get("records")
        .and_then(|r| r.get(&key))
        .context("mcode credential record is not ready")?;
    if state.get("status").and_then(Value::as_str) != Some("authenticated")
        || state.get("generation") != token.get("generation")
        || token.get("generation").is_none()
    {
        bail!("mcode credential state is not ready");
    }
    Ok(Some(serde_json::to_vec(token)?))
}

pub(super) fn fingerprint(bytes: &[u8]) -> String {
    let normalized = serde_json::from_slice::<Value>(bytes)
        .ok()
        .and_then(|mut value| {
            value.as_object_mut()?.remove("generation");
            serde_json::to_vec(&value).ok()
        });
    super::credential_fingerprint(normalized.as_deref().unwrap_or(bytes))
}

/// Writes `bytes` as this data directory's record. A namespace file belongs to
/// one data directory, whose path keys its record, so any other record is a
/// copy's stale key from another path and is dropped in the same write.
pub(super) fn write_locked(lock: &Lock, path: &Path, bytes: &[u8]) -> Result<()> {
    let mut token: Value = serde_json::from_slice(bytes).context("parse mcode credentials")?;
    ensure!(
        token.get("schemaVersion").and_then(Value::as_u64) == Some(1)
            && token.get("clientId").and_then(Value::as_str) == Some("mcode-public")
            && token.get("audience").and_then(Value::as_str) == Some("agent-backend")
            && token.get("tokenType").and_then(Value::as_str) == Some("Bearer")
            && ["accessToken", "refreshToken", "loginEpoch"]
                .iter()
                .all(|key| token
                    .get(key)
                    .and_then(Value::as_str)
                    .is_some_and(|s| !s.is_empty()))
            && token
                .get("scopes")
                .and_then(Value::as_array)
                .is_some_and(|s| s.iter().all(Value::is_string)
                    && s.iter().any(|v| v.as_str() == Some("agent.default")))
            && token.get("expiresAtMs").and_then(Value::as_i64).is_some()
            && token.get("generation").and_then(Value::as_u64).is_some(),
        "invalid mcode credential"
    );
    let namespace = path.parent().context("mcode credential has no namespace")?;
    let region = namespace
        .parent()
        .and_then(Path::file_name)
        .and_then(|s| s.to_str())
        .context("mcode credential has no region")?;
    let build_env = namespace
        .parent()
        .and_then(Path::parent)
        .and_then(Path::file_name)
        .and_then(|s| s.to_str())
        .context("mcode credential has no build environment")?;
    let state_path = namespace.join("auth-state.json");
    super::refuse_symlinked_token("mcode auth state", &state_path)?;
    super::refuse_symlinked_token("mcode credential", path)?;
    let mut payload: Value = match std::fs::read(path) {
        Ok(existing) => {
            serde_json::from_slice(&existing).context("parse existing mcode credentials")?
        }
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => {
            json!({"schemaVersion":1,"records":{}})
        }
        Err(error) => return Err(error.into()),
    };
    let records = payload
        .get_mut("records")
        .and_then(Value::as_object_mut)
        .context("invalid mcode credential records")?;
    let key = record_key(path)?;
    if let Some(existing) = records.get(&key) {
        let generation = existing
            .get("generation")
            .and_then(Value::as_u64)
            .context("existing mcode credential has no generation")?;
        match std::fs::read(&state_path) {
            Ok(state) => {
                let state: Value = serde_json::from_slice(&state)?;
                ensure!(
                    state.get("status").and_then(Value::as_str) == Some("authenticated")
                        && state.get("generation").and_then(Value::as_u64) == Some(generation),
                    "existing mcode credential state is not ready"
                );
            }
            // An interrupted write of ours (see `read_locked`): repair it.
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => {}
            Err(error) => return Err(error.into()),
        }
        token["generation"] = generation.into();
    }
    records.clear();
    let state = json!({"schemaVersion":2,"status":"authenticated","storeKind":"file", "clientId":token["clientId"], "scopes":token["scopes"], "audience":token["audience"], "buildEnv":build_env,"region":region,"generation":token["generation"],"expiresAtMs":token["expiresAtMs"]});
    records.insert(key, token);
    // mcode-tools may keep its old access-token lease until expiry or rejection.
    lock.check()?;
    crate::config::atomic_write(path, &serde_json::to_vec(&payload)?)?;
    lock.check()?;
    crate::config::atomic_write(&state_path, &serde_json::to_vec(&state)?)?;
    Ok(())
}

/// Re-key the one credential copied into a session after profile transfer.
pub(super) fn relocate_staged(path: &Path) -> Result<()> {
    if !path.exists() {
        return Ok(());
    }
    let lock = Lock::acquire(path)?;
    let bytes = std::fs::read(path)?;
    let payload: Value = serde_json::from_slice(&bytes)?;
    let records = payload
        .get("records")
        .and_then(Value::as_object)
        .context("invalid staged mcode credential store")?;
    if records.contains_key(&record_key(path)?) {
        return lock.check();
    }
    ensure!(
        records.len() == 1,
        "staged mcode credential has an ambiguous source key"
    );
    let token = records
        .values()
        .next()
        .context("staged mcode credential is empty")?;
    let state: Value = match std::fs::read(path.with_file_name("auth-state.json")) {
        Ok(state) => serde_json::from_slice(&state)?,
        // Interrupted staging reads as absent; credential sync supplies it.
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => return lock.check(),
        Err(error) => return Err(error.into()),
    };
    ensure!(
        state.get("status").and_then(Value::as_str) == Some("authenticated")
            && token.get("generation").is_some()
            && token.get("generation") == state.get("generation"),
        "staged mcode credential is not ready"
    );
    write_locked(&lock, path, &serde_json::to_vec(token)?)?;
    lock.check()
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::config::HarnessKind;
    use crate::credentials::{CredentialSnapshot, read_credential_file, write_credential_file};

    #[test]
    fn paired_credentials_reject_mismatched_generations_and_restore_after_rotation() {
        let dir = tempfile::tempdir().unwrap();
        let marker = dir.path().join("auth/prod/en/mcode-public/auth.json");
        let mut credential = json!({"schemaVersion":1,"accessToken":"access-1","refreshToken":"refresh-1","tokenType":"Bearer","clientId":"mcode-public","scopes":["agent.default"],"audience":"agent-backend","expiresAtMs":1000,"generation":1,"loginEpoch":"epoch"});
        write_credential_file(
            HarnessKind::Mcode,
            &marker,
            &serde_json::to_vec(&credential).unwrap(),
        )
        .unwrap();
        let state_path = marker.with_file_name("auth-state.json");
        let mut state: Value =
            serde_json::from_slice(&std::fs::read(&state_path).unwrap()).unwrap();
        state["generation"] = 2.into();
        std::fs::write(&state_path, serde_json::to_vec(&state).unwrap()).unwrap();
        assert!(read_credential_file(HarnessKind::Mcode, &marker).is_err());
        credential["generation"] = 2.into();
        credential["refreshToken"] = "refresh-2".into();
        credential["expiresAtMs"] = 2000.into();
        let bytes = serde_json::to_vec(&credential).unwrap();
        assert!(write_credential_file(HarnessKind::Mcode, &marker, &bytes).is_err());
        state["generation"] = 1.into();
        std::fs::write(&state_path, serde_json::to_vec(&state).unwrap()).unwrap();
        write_credential_file(HarnessKind::Mcode, &marker, &bytes).unwrap();
        let (snapshot, read) = read_credential_file(HarnessKind::Mcode, &marker).unwrap();
        assert_eq!(
            snapshot.fingerprint,
            CredentialSnapshot::of(HarnessKind::Mcode, &bytes).fingerprint
        );
        credential["generation"] = 1.into();
        assert_eq!(read, serde_json::to_vec(&credential).unwrap());
        assert_eq!(snapshot.freshness_epoch_ms, Some(2000));
        let state: Value = serde_json::from_slice(&std::fs::read(state_path).unwrap()).unwrap();
        assert_eq!(state["status"], "authenticated");
        assert_eq!(state["generation"], 1);
        // A write interrupted before its state rename reads as absent and the
        // next write repairs it.
        std::fs::remove_file(marker.with_file_name("auth-state.json")).unwrap();
        assert!(
            !read_credential_file(HarnessKind::Mcode, &marker)
                .unwrap()
                .0
                .present
        );
        write_credential_file(HarnessKind::Mcode, &marker, &bytes).unwrap();
        assert!(
            read_credential_file(HarnessKind::Mcode, &marker)
                .unwrap()
                .0
                .present
        );
    }
    #[tokio::test]
    async fn new_canonical_login_replaces_a_longer_lived_old_session_login() {
        let dir = tempfile::tempdir().unwrap();
        let marker = dir.path().join("auth/prod/en/mcode-public/auth.json");
        let mut token = json!({"schemaVersion":1,"accessToken":"old","refreshToken":"old-refresh","tokenType":"Bearer","clientId":"mcode-public","scopes":["agent.default"],"audience":"agent-backend","expiresAtMs":3000,"generation":3,"loginEpoch":"old-epoch"});
        write_credential_file(
            HarnessKind::Mcode,
            &marker,
            &serde_json::to_vec(&token).unwrap(),
        )
        .unwrap();
        token["loginEpoch"] = "new-epoch".into();
        token["accessToken"] = "new".into();
        token["refreshToken"] = "new-refresh".into();
        token["generation"] = 1.into();
        token["expiresAtMs"] = 1000.into();
        let incoming = serde_json::to_vec(&token).unwrap();
        assert!(
            crate::credentials::install_session_credentials(HarnessKind::Mcode, &marker, &incoming)
                .await
                .unwrap()
                .installed
        );
        token["generation"] = 3.into();
        assert_eq!(
            read_credential_file(HarnessKind::Mcode, &marker).unwrap().1,
            serde_json::to_vec(&token).unwrap()
        );
    }

    #[test]
    fn copied_login_is_rekeyed_for_the_target_data_directory() {
        let dir = tempfile::tempdir().unwrap();
        let source = dir
            .path()
            .join("source/auth/prod/en/mcode-public/auth.json");
        let destination = dir
            .path()
            .join("destination/auth/prod/en/mcode-public/auth.json");
        let token = json!({"schemaVersion":1,"accessToken":"access","refreshToken":"refresh","tokenType":"Bearer","clientId":"mcode-public","scopes":["agent.default"],"audience":"agent-backend","expiresAtMs":1000,"generation":1,"loginEpoch":"epoch"});
        let bytes = serde_json::to_vec(&token).unwrap();
        write_credential_file(HarnessKind::Mcode, &source, &bytes).unwrap();
        std::fs::create_dir_all(destination.parent().unwrap()).unwrap();
        std::fs::copy(&source, &destination).unwrap();
        std::fs::copy(
            source.with_file_name("auth-state.json"),
            destination.with_file_name("auth-state.json"),
        )
        .unwrap();
        assert!(read_credential_file(HarnessKind::Mcode, &destination).is_err());
        // A copy that lost its state on the way reads as absent under the
        // source's key too, so the canonical login can repair it.
        std::fs::remove_file(destination.with_file_name("auth-state.json")).unwrap();
        relocate_staged(&destination).unwrap();
        assert!(
            !read_credential_file(HarnessKind::Mcode, &destination)
                .unwrap()
                .0
                .present
        );
        write_credential_file(HarnessKind::Mcode, &destination, &bytes).unwrap();
        assert_eq!(
            read_credential_file(HarnessKind::Mcode, &destination)
                .unwrap()
                .1,
            bytes
        );
        // A second transfer re-keys again only if the first left one record.
        let second = dir
            .path()
            .join("second/auth/prod/en/mcode-public/auth.json");
        std::fs::create_dir_all(second.parent().unwrap()).unwrap();
        std::fs::copy(&destination, &second).unwrap();
        std::fs::copy(
            destination.with_file_name("auth-state.json"),
            second.with_file_name("auth-state.json"),
        )
        .unwrap();
        relocate_staged(&second).unwrap();
        assert_eq!(
            read_credential_file(HarnessKind::Mcode, &second).unwrap().1,
            bytes
        );
    }
}
