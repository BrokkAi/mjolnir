//! Shared verified asset and ONNX Runtime preparation for Guardian.

use std::{sync::Arc, time::Duration};

pub(crate) mod assets;
pub(crate) mod runtime;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum FailureKind {
    Download,
    Verification,
    Load,
    #[cfg(windows)]
    WindowsRuntimeMissing,
}

#[allow(dead_code)] // Diagnostic payloads are logged through Debug by Guardian.
#[derive(Clone, Debug)]
pub(crate) enum RuntimeNotice {
    PlatformUnsupported,
    WindowsRuntimeMissing { missing: Vec<String> },
    CudaLibrariesMissing { missing: Vec<String> },
}

pub(crate) type Notice = Arc<dyn Fn(RuntimeNotice) + Send + Sync>;

#[allow(dead_code)] // Retain structured diagnostics for preparation failures.
#[derive(Debug)]
pub(crate) struct PreparationFailure {
    kind: FailureKind,
    cause: String,
    pub(crate) retry_after: Option<Duration>,
    notice: Option<RuntimeNotice>,
}

impl PreparationFailure {
    fn error(
        kind: FailureKind,
        error: impl std::fmt::Display,
        retry_after: Option<Duration>,
    ) -> anyhow::Error {
        Self {
            kind,
            cause: error.to_string(),
            retry_after,
            notice: None,
        }
        .into()
    }
}

impl std::fmt::Display for PreparationFailure {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        self.cause.fmt(f)
    }
}
impl std::error::Error for PreparationFailure {}
