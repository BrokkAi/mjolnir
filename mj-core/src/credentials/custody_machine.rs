//! Who holds a session's login, and what becomes of a session's copy when its
//! staged home goes away.
//!
//! One module owns three decisions that used to be spread over seven crates:
//!
//! * [`login_custody`]: does a session hold its own copy of the profile's
//!   login, a link to the profile's file, a database export, or no login at
//!   all? Staging, reload, the credential sync's skip rule, the staged-home
//!   ownership probe and the harvest all ask here.
//! * [`harvest_decision`]: may the copy in a stopped session's home be pulled
//!   into the profile?
//! * The retired-login plan ([`authorize`], [`receipt_plan`],
//!   [`ScanEnd::proves_absence`], [`restore_plan`], [`ack_plan`]): how an
//!   in-place Move's receipt travels from the worker to the profile.
//!
//! The model in `custody_machine/model.rs` runs these same functions under
//! every ordering of crashes and lost replies it allows.

use std::path::{Path, PathBuf};

use super::{CredentialSnapshot, PendingRetiredLogin, SyncAction, reconcile};
use crate::config::{AuthScheme, HarnessKind};

/// How a session holds the profile's login.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum Custody {
    /// The session's staged home has a file of its own. The harness in the
    /// session may refresh it; the sync pushes and pulls it.
    Copy,
    /// The staged login is a link to the profile's own file: one file, so
    /// there is nothing to reconcile and no copy to harvest.
    LinkedToProfile,
    /// The staged login is a link to some other file. The sync treats it like
    /// a link to the profile's (a write through any link is refused), but it
    /// is not the profile's login and must not be taken for it.
    LinkedElsewhere,
    /// The harness keeps its logins in its own database. The sync pushes a
    /// changed export and never pulls one.
    Database,
    /// The profile has no login file the sync handles: an API key, an AWS
    /// chain, a local provider.
    NotALogin,
}

impl Custody {
    /// The sync leaves the login file of such a session alone.
    pub const fn skips_login_file_sync(self) -> bool {
        matches!(
            self,
            Self::LinkedToProfile | Self::LinkedElsewhere | Self::NotALogin
        )
    }

    /// The session holds a login file of its own that a harvest may read.
    pub const fn holds_pullable_copy(self) -> bool {
        matches!(self, Self::Copy)
    }

    /// The session's login is a link, whatever it points at.
    pub const fn is_linked(self) -> bool {
        matches!(self, Self::LinkedToProfile | Self::LinkedElsewhere)
    }
}

/// What the profile's authentication says about a login file, as far as
/// custody cares.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum LoginScheme {
    /// The harness's own login writes a credential file.
    NativeFile,
    /// The harness's logins live in its database.
    NativeStore,
    /// Anything else: no login file.
    NoFile,
}

impl From<&AuthScheme> for LoginScheme {
    fn from(scheme: &AuthScheme) -> Self {
        match scheme {
            AuthScheme::NativeLogin => Self::NativeFile,
            AuthScheme::NativeLoginStore => Self::NativeStore,
            AuthScheme::ApiKey { .. }
            | AuthScheme::InlineApiKey
            | AuthScheme::AwsCredentialChain
            | AuthScheme::NoAuthentication => Self::NoFile,
        }
    }
}

impl LoginScheme {
    /// The daemon caches, per profile, only whether the sync skips it, to keep
    /// a Codex configuration from being parsed on every tick. The scheme is
    /// recovered from that answer and the harness.
    pub const fn from_cached_skip(kind: HarnessKind, skips: bool) -> Self {
        if skips {
            Self::NoFile
        } else if kind.keeps_logins_in_database() {
            Self::NativeStore
        } else {
            Self::NativeFile
        }
    }
}

/// Where the staged home's login stands on a target.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum LinkObservation {
    /// Nothing is staged yet; custody says what staging should make.
    ToBeStaged,
    /// The login file is not there.
    Absent,
    /// The login is a regular file.
    Regular,
    /// The login is a link. `points_at` is where it points, or `None` when
    /// the probe could only say that it is a link.
    Link { points_at: Option<PathBuf> },
}

/// The kind of target a session runs on, as far as linking goes.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum TargetKind {
    /// A worker on this machine, outside any container.
    LocalBare,
    /// Every other target: containers, SSH, EC2.
    Other,
}

/// Custody of a session's login.
///
/// A link on disk is a fact whatever the profile's scheme says today, so it
/// is judged first; a session an earlier release staged with a copy keeps
/// [`Custody::Copy`] until it is staged again. Staging asks with
/// [`LinkObservation::ToBeStaged`]: only a worker on this machine, for a
/// harness that can share its login (`shares_local_login`), links.
/// `owning_profile_file` is the file a link must point at to be the
/// profile's.
pub fn login_custody(
    kind: HarnessKind,
    host_runs_workers: bool,
    target: TargetKind,
    scheme: LoginScheme,
    link: &LinkObservation,
    owning_profile_file: &Path,
) -> Custody {
    if kind.shares_local_login()
        && let LinkObservation::Link { points_at } = link
    {
        return match points_at {
            Some(points_at) if points_at != owning_profile_file => Custody::LinkedElsewhere,
            _ => Custody::LinkedToProfile,
        };
    }
    match scheme {
        LoginScheme::NativeStore => Custody::Database,
        LoginScheme::NoFile => Custody::NotALogin,
        LoginScheme::NativeFile => {
            if matches!(link, LinkObservation::ToBeStaged)
                && host_runs_workers
                && target == TargetKind::LocalBare
                && kind.shares_local_login()
            {
                Custody::LinkedToProfile
            } else {
                Custody::Copy
            }
        }
    }
}

/// Custody of a login read from a regular file in a staged home: tells
/// whether the profile signs in with a login file at all. Callers that hold
/// no link observation ask this.
pub fn copied_login_custody(kind: HarnessKind, scheme: LoginScheme) -> Custody {
    login_custody(
        kind,
        false,
        TargetKind::Other,
        scheme,
        &LinkObservation::Regular,
        Path::new(""),
    )
}

/// Every way a session's staged home leaves service. [`harvest_decision`] is
/// the same on each; what differs is whether the path asks.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum StopPath {
    /// A sub-agent parks.
    Park,
    /// An in-place Move retires the source harness.
    InPlaceMove,
    /// A session closes.
    Close,
    /// A session suspends.
    Suspend,
    /// A session is destroyed.
    Destroy,
    /// A host is destroyed with sessions on it (EC2).
    HostDestroy,
    /// A stopped worker is restaged: resume repair stages the profile again
    /// over the home the stopped worker left.
    WorkerReplacement,
}

impl StopPath {
    pub const ALL: [Self; 7] = [
        Self::Park,
        Self::InPlaceMove,
        Self::Close,
        Self::Suspend,
        Self::Destroy,
        Self::HostDestroy,
        Self::WorkerReplacement,
    ];

    /// Whether the code behind this path asks [`harvest_decision`] before it
    /// removes or overwrites the staged home. The model reads this table; the
    /// call sites it mirrors are `harvest_parked_login` in
    /// `mj-controller/.../subagent_park.rs` and `capture_retired_login` in
    /// `mj-worker/.../reload_commit.rs`.
    pub const fn calls_harvest(self) -> bool {
        matches!(self, Self::Park | Self::InPlaceMove)
    }
}

/// Whether the session's profile is still configured.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ProfileState {
    Missing,
    Present,
}

/// What a staged home's copy was found to be.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum CopyReading {
    /// No readable regular file.
    Absent,
    /// A file, and whether it is a grant the profile could use.
    Present { harvestable: bool },
}

/// Everything [`harvest_decision`] reads about one stopped session.
#[derive(Debug, Clone, Copy)]
pub struct HarvestFacts<'a> {
    pub kind: HarnessKind,
    pub custody: Custody,
    /// The staged home exists and belongs to this session (a remote probe
    /// failing closed answers `false`).
    pub staged_home_owned: bool,
    /// The profile `ownership.json` names, when the file exists.
    pub ownership_profile: Option<&'a str>,
    /// The profile the session was staged for.
    pub expected_profile: &'a str,
    pub profile: ProfileState,
    /// The staged login file is the profile's own file.
    pub staged_is_profile_file: bool,
    /// The process that wrote the copy has exited.
    pub writer_gone: bool,
    /// The worker's `pending-reload.json` exists: its home may be half
    /// replaced, so its login and `ownership.json` can name different
    /// profiles. Park and the in-place Move capture hold the worker at a
    /// barrier or inside the reload, where this cannot be; a stop path that
    /// reaches a crashed worker must read it.
    pub reload_commit_pending: bool,
    pub copy: CopyReading,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Harvest {
    /// Adopt the copy into the profile (newest wins there).
    Adopt,
    Skip(SkipReason),
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum SkipReason {
    NoStagedHome,
    HarnessCopiesNothing,
    ProfileGone,
    CustodyHoldsNoCopy(Custody),
    OwnershipNamesAnotherProfile,
    StagedHomeIsTheProfile,
    WriterStillRunning,
    ReloadCommitPending,
    NoCopy,
    NotHarvestable,
}

/// The reasons to skip that need no read of the staged home. A caller that
/// would otherwise read the home over SSH asks this first.
pub fn harvest_skip_before_read(facts: &HarvestFacts<'_>) -> Option<SkipReason> {
    if !facts.staged_home_owned {
        return Some(SkipReason::NoStagedHome);
    }
    if super::copied_login_relative_path(facts.kind).is_none() {
        return Some(SkipReason::HarnessCopiesNothing);
    }
    if facts.profile == ProfileState::Missing {
        return Some(SkipReason::ProfileGone);
    }
    if !facts.custody.holds_pullable_copy() {
        return Some(SkipReason::CustodyHoldsNoCopy(facts.custody));
    }
    if facts.staged_is_profile_file {
        return Some(SkipReason::StagedHomeIsTheProfile);
    }
    None
}

/// The reasons to skip that need no look at the copy. A caller asks this
/// before it reads or validates the login file: a home staged for another
/// profile, or half replaced by a reload, has a login that is not this
/// profile's to judge, and reading it can fail for reasons that do not matter.
pub fn harvest_skip_before_copy(facts: &HarvestFacts<'_>) -> Option<SkipReason> {
    if let Some(skip) = harvest_skip_before_read(facts) {
        return Some(skip);
    }
    if facts
        .ownership_profile
        .is_some_and(|owner| owner != facts.expected_profile)
    {
        return Some(SkipReason::OwnershipNamesAnotherProfile);
    }
    if !facts.writer_gone {
        return Some(SkipReason::WriterStillRunning);
    }
    if facts.reload_commit_pending {
        return Some(SkipReason::ReloadCommitPending);
    }
    None
}

/// Whether the copy in a stopped session's home is pulled into the profile.
///
/// The copy may be read only after the process that wrote it is gone, and
/// only from a home that was staged for this profile: ownership naming
/// another profile means a Move's files are mid-flight.
pub fn harvest_decision(facts: &HarvestFacts<'_>) -> Harvest {
    if let Some(skip) = harvest_skip_before_copy(facts) {
        return Harvest::Skip(skip);
    }
    match facts.copy {
        CopyReading::Absent => Harvest::Skip(SkipReason::NoCopy),
        CopyReading::Present { harvestable: false } => Harvest::Skip(SkipReason::NotHarvestable),
        CopyReading::Present { harvestable: true } => Harvest::Adopt,
    }
}

// ---- The retired-login plan --------------------------------------------

/// The identity a worker's receipt carries.
#[derive(Debug, Clone, Copy)]
pub struct ReceiptIdentity<'a> {
    pub operation_id: &'a str,
    pub profile_id: &'a str,
    pub harness: HarnessKind,
    pub store_id: &'a str,
}

/// The daemon's own durable record authorizes a receipt, never the worker's
/// word: a worker-supplied identity cannot pick the profile it lands in.
pub fn authorize<'a>(
    receipt: &ReceiptIdentity<'_>,
    pending: &'a [PendingRetiredLogin],
) -> Option<&'a PendingRetiredLogin> {
    pending.iter().find(|row| {
        row.operation_id == receipt.operation_id
            && row.source_profile_id == receipt.profile_id
            && row.harness_kind == receipt.harness
            && row.store_id == receipt.store_id
    })
}

/// The source profile of an authorized receipt, as the daemon finds it now.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum SourceProfile {
    Missing,
    HarnessDiffers,
    Present,
}

/// What the daemon does with one receipt the worker listed.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ReceiptPlan {
    /// Not in the daemon's records: leave it, report a failure.
    Refuse,
    /// Adopt into the profile, then acknowledge, then clear the row.
    Adopt,
    /// The profile is gone: nothing to adopt, acknowledge and clear.
    DiscardWithoutAdopting,
    /// Leave the receipt and the row for a retry, report a failure.
    Retain,
}

pub fn receipt_plan(authorized: bool, source: SourceProfile) -> ReceiptPlan {
    if !authorized {
        return ReceiptPlan::Refuse;
    }
    match source {
        SourceProfile::Missing => ReceiptPlan::DiscardWithoutAdopting,
        SourceProfile::HarnessDiffers => ReceiptPlan::Retain,
        SourceProfile::Present => ReceiptPlan::Adopt,
    }
}

/// How a scan of the worker's receipts ended.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct ScanEnd {
    /// The worker could not list (a reload is still committing), or has no
    /// receipt call at all.
    pub deferred: bool,
    /// An acknowledgement failed, so what the worker still holds is unknown.
    pub rpc_failed: bool,
}

impl ScanEnd {
    /// A row whose receipt never appeared may be pruned only after a scan
    /// that could have listed every receipt.
    pub const fn proves_absence(self) -> bool {
        !self.deferred && !self.rpc_failed
    }
}

/// A paged listing makes progress or fails: the cursor moves forward when
/// there is more.
pub fn page_advances(cursor: Option<&str>, last: Option<&str>, has_more: bool) -> bool {
    !has_more || last.is_some_and(|last| cursor.is_none_or(|cursor| last > cursor))
}

/// What the worker's recovery does with the retired receipt when it
/// replays a committed reload over the staged home.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Restore {
    /// Write the receipt's login (copy form) into the destination.
    Write,
    Keep(KeepReason),
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum KeepReason {
    DestinationSharesTheProfileLogin,
    NoReceipt,
    OtherProfileOrHarness,
    DestinationIsALink,
    DestinationNotARegularFile,
    DestinationHoldsTheSameCopy,
    DestinationIsNewer,
}

/// The destination's login after the overlay.
#[derive(Debug, Clone, Copy)]
pub enum Destination<'a> {
    Absent,
    /// A link on the path to the login file.
    Link,
    NotARegularFile,
    Regular(&'a [u8]),
}

/// Facts for [`restore_plan`].
#[derive(Debug, Clone, Copy)]
pub struct RestoreFacts<'a> {
    pub shares_profile_login: bool,
    pub receipt: Option<&'a [u8]>,
    pub same_profile_and_harness: bool,
    pub destination: Destination<'a>,
    pub kind: HarnessKind,
}

/// The reasons to keep that need no look at the destination. A caller asks
/// this before it reads anything there: a destination that cannot be read must
/// not fail a reload the identity already settles.
pub fn restore_gate(
    shares_profile_login: bool,
    has_receipt: bool,
    same_profile_and_harness: bool,
) -> Option<KeepReason> {
    if shares_profile_login {
        Some(KeepReason::DestinationSharesTheProfileLogin)
    } else if !has_receipt {
        Some(KeepReason::NoReceipt)
    } else if !same_profile_and_harness {
        Some(KeepReason::OtherProfileOrHarness)
    } else {
        None
    }
}

/// Restoration never replaces a newer destination, never writes through a
/// link, and keeps an unequal login of equal freshness out of the way no
/// longer than needed: equal freshness with different bytes is replaced.
pub fn restore_plan(facts: &RestoreFacts<'_>) -> Restore {
    if let Some(keep) = restore_gate(
        facts.shares_profile_login,
        facts.receipt.is_some(),
        facts.same_profile_and_harness,
    ) {
        return Restore::Keep(keep);
    }
    let receipt = facts.receipt.expect("the gate passes only with a receipt");
    match facts.destination {
        Destination::Link => Restore::Keep(KeepReason::DestinationIsALink),
        Destination::NotARegularFile => Restore::Keep(KeepReason::DestinationNotARegularFile),
        Destination::Absent => Restore::Write,
        Destination::Regular(current) => {
            let copy = super::credential_copy_for_harness(facts.kind, receipt);
            if copy.as_ref() == current {
                return Restore::Keep(KeepReason::DestinationHoldsTheSameCopy);
            }
            if reconcile(
                &CredentialSnapshot::of(facts.kind, current),
                &CredentialSnapshot::of(facts.kind, receipt),
            ) == SyncAction::Push
            {
                Restore::Keep(KeepReason::DestinationIsNewer)
            } else {
                Restore::Write
            }
        }
    }
}

/// What the worker does with an acknowledgement of a receipt.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Ack {
    /// A reload is still committing: the receipt is not final.
    RefuseReloadCommitting,
    /// The receipt changed after the daemon read it: refuse, keep it.
    RefuseChanged,
    Delete,
    /// Already gone: acknowledging again is harmless.
    AlreadyGone,
}

/// What the worker holds under a receipt's id.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Held<'a> {
    Nothing,
    /// A receipt that carries no login (a capture that found none).
    NoLogin,
    /// A receipt with a login, by fingerprint.
    Login(&'a str),
}

pub fn ack_plan(wal_pending: bool, held: Held<'_>, expected: &str) -> Ack {
    if wal_pending {
        return Ack::RefuseReloadCommitting;
    }
    match held {
        Held::Nothing => Ack::AlreadyGone,
        Held::NoLogin => Ack::Delete,
        Held::Login(held) if held == expected => Ack::Delete,
        Held::Login(_) => Ack::RefuseChanged,
    }
}

// ---- Is the profile signed in with a login file? ------------------------

/// What reading a profile's login file found.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum LoginFile<'a> {
    Absent,
    Unreadable,
    Present { auth_mode: Option<&'a str> },
}

/// How a Codex profile that talks to OpenAI itself signs in. A missing file
/// leaves the target free to supply credentials; an unreadable or
/// unrecognized one still protects a possible ChatGPT login from inherited API
/// credentials.
pub fn codex_login_from_file(file: LoginFile<'_>) -> Option<crate::config::CodexLogin> {
    use crate::config::CodexLogin;
    match file {
        LoginFile::Absent => None,
        LoginFile::Unreadable => Some(CodexLogin::ChatGpt),
        LoginFile::Present { auth_mode } => Some(match auth_mode {
            Some("apikey") => CodexLogin::ApiKey,
            _ => CodexLogin::ChatGpt,
        }),
    }
}

/// A profile that signs in with a login file has none to launch with: the
/// file is absent and no key in the environment stands in for it.
pub fn native_login_missing(custody: Custody, file_present: bool, supplies_key: bool) -> bool {
    custody.holds_pullable_copy() && !file_present && !supplies_key
}

#[cfg(test)]
mod model;
