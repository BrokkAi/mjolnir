//! Checkpoint export, latching, verification, and archive bookkeeping.

mod mirror_source;

use std::collections::BTreeSet;
use std::ffi::OsStr;
use std::path::{Path, PathBuf};
use std::time::{Duration, Instant};

use anyhow::{Context, Result, bail, ensure};

use crate::session_manager::{
    ManagedSessionHandle, ManagedSessionLease, SessionManagerControl, StandaloneSession,
    new_command_id, worker_connect_needs_restart,
};
use crate::worker_client::RelayRejected;
use mj_checkpoint::checkpoint::{
    CheckpointRepositoryCapture, CheckpointRepositorySpec, checkpoint_sha256,
};
use mj_core::config::HarnessKind;
use mj_core::state::{
    CheckpointMetadata, ManagedSessionSnapshot, SessionRecord, SessionState, State,
};

use crate::targets::{self, CommandExecutor, CommandOutput, CommandSpec};
use mj_core::relay::{RelayCommand, RelayCursor, RelayExecutionState};

use super::backend::backend_locator;
use super::worker_restart::{InstalledWorkerRestart, RESTART_FOR_CHECKPOINT};
use super::{Controller, execute_checked};

/// Where one session's work lives on its target.
///
/// Produced by [`Controller::session_export_layout`] and used both to build a
/// checkpoint export specification and to run the worker's export commands
/// against the right repository.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SessionExportLayout {
    /// The provisioned target the session's commands run on.
    pub backend: targets::TargetLocator,
    /// The directory on the target that every repository is relative to.
    pub workspace_root: String,
    /// The id, within `repositories`, of the repository a caller means when it
    /// names no repository.
    pub primary_repository: String,
    pub repositories: Vec<CheckpointRepositorySpec>,
    /// The directory holding the report directories of the session's
    /// sub-agents, as the target resolves it from the login directory. It
    /// need not exist yet.
    pub report_root: String,
    /// Set when the session works in a Hel-owned worktree of the user's own
    /// checkout, which is what records the branch and base commit an export
    /// compares against.
    pub managed_worktree: Option<mj_core::state::ManagedWorktree>,
}

/// The id a host checkout's layout gives its one repository, whatever the
/// session's bundle calls that repository.
pub const HOST_CHECKOUT_REPOSITORY: &str = "project";

/// How long an idle relay may fail to admit a barrier before its worker is
/// treated as wedged. Busy recovery checkpoints defer immediately. A close
/// sends a non-steering turn cancellation and gives the worker this same
/// bounded interval to settle before recovery restarts it.
pub(in crate::controller) const CHECKPOINT_BARRIER_TIMEOUT: Duration = Duration::from_secs(30);
/// A close gets a fresh cancellation grace period once the worker accepts the
/// request. This keeps an expensive status sync from consuming the whole
/// cancellation budget before the worker has had a chance to settle.
pub(in crate::controller) const CHECKPOINT_CANCEL_TIMEOUT: Duration = Duration::from_secs(30);
/// After a wedged ACP forces a worker restart, wait as long as native-session
/// startup: session/load of a long kimi transcript can outlast 30s.
pub(in crate::controller) const CHECKPOINT_BARRIER_TIMEOUT_AFTER_RESTART: Duration =
    Duration::from_secs(300);

mod archives;
pub use archives::*;
mod export;
pub use export::*;
mod host_cache;
pub use host_cache::*;
mod purge;
pub use purge::*;
mod leftovers;
pub use leftovers::*;
mod lease;
pub use lease::*;
mod barrier;
mod latched;
pub(in crate::controller) use latched::{BarrierRecoveryOutcome, lost_wakes_notice};
pub(super) mod layout;
mod persist;
mod relay;
pub use barrier::*;
mod workspace_lease;
pub use workspace_lease::*;
mod validate;
use validate::*;
mod staging;
pub(super) use staging::*;

// The stand-in relay; the `test-support` feature lends it to mj-daemon's tests.
#[doc(hidden)]
pub mod stand_in;
#[cfg(test)]
pub(crate) mod tests;
#[cfg(test)]
use mj_checkpoint::checkpoint::CHECKPOINT_EXPORT_PROTOCOL_VERSION;
