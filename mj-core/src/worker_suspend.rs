//! Target-owned process quiescence requests and receipts for an accepted suspend.

use std::path::{Path, PathBuf};

use anyhow::{Context, Result, ensure};
use serde::{Deserialize, Serialize};

pub const ACCEPTED: &str = "suspend-operation.json";
pub const CAPABILITY: &str = "suspend-worker.json";
pub const REQUEST: &str = "suspend-request.json";
pub const RECEIPT: &str = "suspend-receipt.json";
pub const PROGRESS: &str = "suspend-progress.json";
pub const RESTART: &str = "suspend-restart.json";

/// The checkout and process scope of an accepted checkpoint-only suspend.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct SuspendCapture {
    pub operation: String,
    pub checkout: PathBuf,
    pub child_sessions: Vec<String>,
}

impl SuspendCapture {
    pub fn matches_scope(&self, checkout: &Path, child_sessions: &[String]) -> bool {
        self.checkout == checkout
            && self
                .child_sessions
                .iter()
                .collect::<std::collections::BTreeSet<_>>()
                == child_sessions
                    .iter()
                    .collect::<std::collections::BTreeSet<_>>()
    }
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(untagged)]
pub enum AcceptedSuspend {
    Scoped(SuspendCapture),
    Legacy(String),
}

impl AcceptedSuspend {
    pub fn operation(&self) -> &str {
        match self {
            Self::Scoped(scope) => &scope.operation,
            Self::Legacy(operation) => operation,
        }
    }

    pub fn scope(&self) -> Option<&SuspendCapture> {
        match self {
            Self::Scoped(scope) => Some(scope),
            Self::Legacy(_) => None,
        }
    }
}

/// Validate checkpoint-only capture before accessing its checkout or stopping writers.
pub fn validate_capture_acceptance(root: &Path, capture: &SuspendCapture) -> Result<()> {
    let accepted: AcceptedSuspend =
        read(root, ACCEPTED)?.context("managed clone capture has no accepted suspend operation")?;
    ensure!(
        capture.operation == accepted.operation(),
        "capture worker belongs to a different suspend operation"
    );
    if let Some(scope) = accepted.scope() {
        ensure!(
            capture.checkout == scope.checkout,
            "capture worker belongs to a different checkout"
        );
        ensure!(
            scope.matches_scope(&capture.checkout, &capture.child_sessions),
            "capture worker belongs to different child sessions"
        );
    }
    Ok(())
}

/// Validate the durable acceptance before stopping or acknowledging its receipt.
pub fn validate_accepted_scope(
    root: &Path,
    operation: &str,
    checkout: &Path,
    child_sessions: &[String],
    required: bool,
) -> Result<()> {
    let accepted = read::<AcceptedSuspend>(root, ACCEPTED)?;
    if required {
        ensure!(
            accepted.as_ref().and_then(AcceptedSuspend::scope).is_some(),
            "scoped suspend acceptance is required for quiescence"
        );
    }
    if let Some(accepted) = accepted {
        ensure!(
            accepted.operation() == operation,
            "suspend operation does not match acceptance"
        );
        if let Some(scope) = accepted.scope() {
            ensure!(
                scope.matches_scope(checkout, child_sessions),
                "suspend scope does not match acceptance"
            );
        }
    }
    Ok(())
}

#[derive(Debug, Copy, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct WorkerIdentity {
    pub pid: u32,
    pub start: u64,
}

impl WorkerIdentity {
    pub fn is_alive(self) -> Result<bool> {
        #[cfg(target_os = "linux")]
        {
            let stat = match std::fs::read_to_string(format!("/proc/{}/stat", self.pid)) {
                // A process caught mid-exit can yield an empty stat.
                Ok(stat) if stat.is_empty() => return Ok(false),
                Ok(stat) => stat,
                Err(error)
                    if error.kind() == std::io::ErrorKind::NotFound
                        || error.raw_os_error() == Some(libc::ESRCH) =>
                {
                    return Ok(false);
                }
                Err(error) => return Err(error.into()),
            };
            let (_, fields) = stat.rsplit_once(')').context("malformed worker stat")?;
            let mut fields = fields.split_whitespace();
            let state = fields
                .next()
                .context("worker stat is missing its process state")?;
            let start: u64 = fields
                .nth(18)
                .context("worker stat is missing its birth identity")?
                .parse()?;
            Ok(start == self.start && !matches!(state, "Z" | "X"))
        }
        #[cfg(target_os = "macos")]
        {
            let mut info = std::mem::MaybeUninit::<libc::proc_bsdinfo>::zeroed();
            let size = std::mem::size_of::<libc::proc_bsdinfo>() as libc::c_int;
            // SAFETY: the buffer has exactly the size passed to libproc.
            let written = unsafe {
                libc::proc_pidinfo(
                    self.pid as libc::c_int,
                    libc::PROC_PIDTBSDINFO,
                    0,
                    info.as_mut_ptr().cast(),
                    size,
                )
            };
            if written == size {
                // SAFETY: libproc wrote the entire buffer.
                let info = unsafe { info.assume_init() };
                let start = info
                    .pbi_start_tvsec
                    .saturating_mul(1_000_000)
                    .saturating_add(info.pbi_start_tvusec);
                Ok(start == self.start && info.pbi_status != libc::SZOMB)
            } else {
                Ok(false)
            }
        }
        #[cfg(not(any(target_os = "linux", target_os = "macos")))]
        anyhow::bail!("worker process identity requires Linux or macOS")
    }
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct SuspendRequest {
    pub operation: String,
    pub worker: WorkerIdentity,
    pub checkout: PathBuf,
    #[serde(default)]
    pub child_sessions: Vec<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct SuspendReceipt {
    pub operation: String,
    pub error: Option<String>,
}

#[derive(Debug, Serialize, Deserialize)]
pub struct SuspendProgress {
    pub operation: String,
    pub remaining_pids: Vec<u32>,
}

pub fn read<T: serde::de::DeserializeOwned>(root: &Path, name: &str) -> Result<Option<T>> {
    let path = root.join(name);
    match std::fs::read(&path) {
        Ok(bytes) => Ok(Some(
            serde_json::from_slice(&bytes).with_context(|| format!("decode {}", path.display()))?,
        )),
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => Ok(None),
        Err(error) => Err(error).with_context(|| format!("read {}", path.display())),
    }
}

pub fn write<T: Serialize>(root: &Path, name: &str, value: &T) -> Result<()> {
    crate::config::atomic_write_existing(&root.join(name), &serde_json::to_vec(value)?)
}

#[cfg(test)]
mod accepted_suspend_tests {
    use super::*;

    #[test]
    fn scoped_acceptance_roundtrips_and_legacy_strings_remain_readable() {
        let scope = SuspendCapture {
            operation: "op".into(),
            checkout: "/checkout".into(),
            child_sessions: vec!["child".into()],
        };
        let encoded = serde_json::to_string(&AcceptedSuspend::Scoped(scope.clone())).unwrap();
        let decoded: AcceptedSuspend = serde_json::from_str(&encoded).unwrap();
        assert_eq!(decoded.scope(), Some(&scope));
        assert_eq!(decoded.operation(), "op");
        let legacy: AcceptedSuspend = serde_json::from_str("\"old\"").unwrap();
        assert_eq!(legacy.operation(), "old");
        assert!(legacy.scope().is_none());
    }

    #[test]
    fn suspend_scope_matches_checkout_and_unordered_children() {
        let scope = SuspendCapture {
            operation: "op".into(),
            checkout: "/checkout".into(),
            child_sessions: vec!["a".into(), "b".into()],
        };
        assert!(scope.matches_scope(Path::new("/checkout"), &["b".into(), "a".into()]));
        assert!(!scope.matches_scope(Path::new("/other"), &["a".into(), "b".into()]));
        assert!(!scope.matches_scope(Path::new("/checkout"), &["a".into()]));
    }

    #[test]
    fn capture_acceptance_supports_scoped_and_legacy_records() {
        let root = tempfile::tempdir().unwrap();
        let capture = SuspendCapture {
            operation: "op".into(),
            checkout: root.path().into(),
            child_sessions: vec!["a".into(), "b".into()],
        };
        assert!(validate_capture_acceptance(root.path(), &capture).is_err());
        write(root.path(), ACCEPTED, &capture).unwrap();
        validate_capture_acceptance(root.path(), &capture).unwrap();
        let mut other = capture.clone();
        other.child_sessions.push("c".into());
        assert!(validate_capture_acceptance(root.path(), &other).is_err());
        other = capture.clone();
        other.checkout = root.path().join("other");
        assert!(validate_capture_acceptance(root.path(), &other).is_err());
        other = capture.clone();
        other.operation = "other".into();
        assert!(validate_capture_acceptance(root.path(), &other).is_err());
        write(root.path(), ACCEPTED, &"op").unwrap();
        validate_capture_acceptance(root.path(), &capture).unwrap();
    }
}
