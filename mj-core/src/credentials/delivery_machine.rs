//! The decisions that deliver a profile's login to its sessions, judge a
//! refused login, and hand an authentication-failed turn's retry to its
//! worker. All are pure: production gathers the facts once, asks, and acts on
//! the answer, and the model in `delivery_machine/model.rs` asks the same
//! functions under every ordering of renewals, crashes and lost replies.
//!
//! * [`login_step`]: one step of a session's login reconciliation, after each
//!   reply (what the loop in `reconcile_credentials_observed` decides).
//! * [`refusal_verdict`]: whether the provider refused the profile's current
//!   login, or only a token that was already replaced. A refusal needs a
//!   reading taken under the native login lock.
//! * [`retry_owner`]: whether the worker submits the retry of an
//!   authentication-failed turn now. The worker owns that fact; the daemon
//!   only reads what the worker publishes ([`hold_verdict`]).
//! * [`target_admission`]: whether a sync may use a session's connection now.
//!   One answer for the session, its profile ownership and the published
//!   target list, and for the reason a session is skipped.
use super::{
    AuthenticationVerdict, CredentialSnapshot, LoginConclusion, LoginDeliveryState,
    LoginFailureVerdict, LoginFingerprint, SyncAction, classify_authentication_failure,
    credential_copy_for_harness, reconcile,
};
use crate::config::HarnessKind;

/// Which way a session's copy and the profile's login converge. `desired` is
/// the profile's login as the session may hold it.
///
/// A harness whose copies omit the refresh token never lets a copy replace the
/// profile unless it is strictly newer (it carries its own login): a copy that
/// merely expires later has no refresh token to adopt. Otherwise the session
/// is pushed whenever it differs from `desired`, so a copy staged before that
/// rule, which still holds the refresh token, converges at the same expiry.
pub fn session_copy_action(
    kind: HarnessKind,
    canonical: &CredentialSnapshot,
    desired: &CredentialSnapshot,
    session: &CredentialSnapshot,
) -> SyncAction {
    let action = reconcile(canonical, session);
    if !kind.copies_omit_refresh_token() || action == SyncAction::Pull {
        return action;
    }
    if !canonical.present {
        return action;
    }
    if !session.present {
        return SyncAction::Push;
    }
    if session.fingerprint == desired.fingerprint
        || (canonical.freshness_epoch_ms.is_none() && session.freshness_epoch_ms.is_none())
    {
        return SyncAction::None;
    }
    SyncAction::Push
}

/// What the session should hold for the profile login `bytes` (read as
/// `canonical`): the login as the harness may hold it. For Claude that omits
/// the refresh token, so the copy can never spend the grant the daemon alone
/// refreshes (#1490). Returns the bytes and their snapshot.
pub fn desired_login(
    kind: HarnessKind,
    canonical: &CredentialSnapshot,
    bytes: &[u8],
) -> (Vec<u8>, CredentialSnapshot) {
    let desired_bytes = if kind.copies_omit_refresh_token() {
        credential_copy_for_harness(kind, bytes).into_owned()
    } else {
        bytes.to_owned()
    };
    let desired = if canonical.present {
        CredentialSnapshot::of(kind, &desired_bytes)
    } else {
        CredentialSnapshot::absent()
    };
    (desired_bytes, desired)
}

/// What a login step knows about the profile and the session.
#[derive(Clone, Copy, Debug)]
pub struct LoginView<'a> {
    pub kind: HarnessKind,
    /// The profile's login as the pass last read it.
    pub canonical: &'a CredentialSnapshot,
    /// [`desired_login`] of that reading.
    pub desired: &'a CredentialSnapshot,
    /// What the session's worker reported holding.
    pub session: &'a CredentialSnapshot,
    /// No snapshot has changed since the pass began.
    pub unchanged: bool,
}

/// The worker's answer to the request a step sent, or the first look.
#[derive(Clone, Copy, Debug)]
pub enum LoginReply<'a> {
    /// The session's snapshot is in hand and nothing has been sent.
    Observed,
    /// `InstallCredentials` returned the snapshot the worker retained.
    Installed(&'a CredentialSnapshot),
    /// `ReadCredentials` returned the session's copy.
    Received {
        incoming: &'a CredentialSnapshot,
        holds_refresh_token: bool,
    },
    /// The profile's owner decided on the received copy.
    Adopted {
        incoming: &'a CredentialSnapshot,
        installed: bool,
        /// What the profile retains now.
        retained: &'a CredentialSnapshot,
    },
}

/// What a login reconciliation does next.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum LoginStep {
    /// Ask the worker to install `desired`.
    Push,
    /// Ask the worker for its copy.
    Pull,
    /// Offer the received copy to the profile's owner.
    Adopt,
    /// A destination retained a different generation: read the profile again
    /// and decide against `session`. `pulled` says the copy was adopted.
    Reread {
        session: CredentialSnapshot,
        pulled: bool,
    },
    Done(LoginEnd),
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum LoginEnd {
    /// The copies agree or nothing can be decided. `unchanged` says the very
    /// login this pass read is the one the session holds, which is what lets a
    /// failed turn's token be judged; `unordered` says neither copy reports a
    /// freshness, so both are left alone.
    InSync { unchanged: bool, unordered: bool },
    /// The worker retained the pushed login.
    Pushed,
    /// The worker retained something else that is not newer than the profile.
    PushMismatch,
    /// The session's copy has no refresh token and can never become the
    /// profile's login.
    CopyIgnored,
    /// The session's copy became the profile's login.
    Pulled,
    /// The profile retained its login and nothing observed changed.
    NoProgress,
}

/// The one decision made after every reply in a session's login
/// reconciliation. The caller sends what the step asks for, then asks again
/// with the reply.
pub fn login_step(view: &LoginView<'_>, reply: LoginReply<'_>) -> LoginStep {
    let LoginView {
        kind,
        canonical,
        desired,
        session,
        unchanged,
    } = *view;
    match reply {
        LoginReply::Observed => match session_copy_action(kind, canonical, desired, session) {
            SyncAction::None => LoginStep::Done(LoginEnd::InSync {
                // Only this original, identical snapshot can identify the
                // login the failing session held. A concurrent refresh is not
                // evidence that the newly observed login was refused. A copy
                // without the refresh token holds the same login.
                unchanged: unchanged
                    && canonical.present
                    && session.present
                    && session.fingerprint == desired.fingerprint,
                unordered: canonical.present
                    && session.present
                    && canonical.fingerprint != session.fingerprint
                    && canonical.freshness_epoch_ms.is_none()
                    && session.freshness_epoch_ms.is_none(),
            }),
            SyncAction::Push => LoginStep::Push,
            SyncAction::Pull => LoginStep::Pull,
        },
        LoginReply::Installed(installed) => {
            if installed.present && installed.fingerprint == desired.fingerprint {
                LoginStep::Done(LoginEnd::Pushed)
            } else if session_copy_action(kind, canonical, desired, installed) != SyncAction::Pull {
                LoginStep::Done(LoginEnd::PushMismatch)
            } else {
                LoginStep::Reread {
                    session: installed.clone(),
                    pulled: false,
                }
            }
        }
        LoginReply::Received {
            holds_refresh_token,
            ..
        } => {
            // A copy without the refresh token cannot become the profile's
            // login, however late it expires, nor bring back a login the host
            // no longer has (a logout).
            if kind.copies_omit_refresh_token() && !holds_refresh_token {
                LoginStep::Done(LoginEnd::CopyIgnored)
            } else {
                LoginStep::Adopt
            }
        }
        LoginReply::Adopted {
            incoming,
            installed,
            retained,
        } => {
            if installed {
                if kind.copies_omit_refresh_token() {
                    // The adopted login still sits in the session with its
                    // refresh token: reread the profile and push the copy
                    // without it back.
                    LoginStep::Reread {
                        session: session.clone(),
                        pulled: true,
                    }
                } else {
                    LoginStep::Done(LoginEnd::Pulled)
                }
            } else if retained != canonical || incoming != session {
                LoginStep::Reread {
                    session: incoming.clone(),
                    pulled: false,
                }
            } else {
                LoginStep::Done(LoginEnd::NoProgress)
            }
        }
    }
}

/// What the pass's reading of a rejected login says about the one it
/// rejected.
#[derive(Clone, Copy, Debug)]
pub struct RefusalEvidence<'a> {
    /// Hash of the access token the failed turn used.
    pub failed: Option<&'a str>,
    /// Hash of the access token of the login being delivered to the session.
    pub login_token: Option<&'a str>,
    /// That login was read while holding the native login lock.
    pub login_under_lock: bool,
    /// The pass's own reading, taken after this failure, when the pass was
    /// triggered by this session.
    pub pinned: Option<PinnedReading>,
}

#[derive(Clone, Copy, Debug)]
pub struct PinnedReading {
    pub under_lock: bool,
    /// It holds the same bytes as the login being delivered.
    pub same_bytes: bool,
}

/// The login token a refusal may be judged against, or `None` when the
/// reading is not evidence. A renewal holds the native lock for its whole
/// exchange, so a plain read can return the login being replaced and make the
/// old token look current. The newest reading itself was read under the lock,
/// or this pass's pinned reading was and holds the same bytes. The pinned
/// reading was taken after this failure, so evidence from an earlier
/// failure's pass can never count.
pub fn locked_evidence<'a>(evidence: &RefusalEvidence<'a>) -> Option<&'a str> {
    evidence
        .pinned
        .filter(|pinned| evidence.login_under_lock || (pinned.under_lock && pinned.same_bytes))
        .and(evidence.login_token)
}

/// Whether the failed token is still the profile's current one. Refused only
/// on locked evidence about the same token; unknown otherwise.
pub fn refusal_verdict(evidence: &RefusalEvidence<'_>) -> AuthenticationVerdict {
    classify_authentication_failure(evidence.failed, locked_evidence(evidence))
}

/// What the worker's journal says about the turn that completed last.
#[derive(Clone, Copy, Debug)]
pub struct IntentFacts<'a> {
    /// The harness is Claude, the only one whose retry the worker owns.
    pub claude: bool,
    /// The work waits on a person (assessment questions, a paused or
    /// budget-limited goal) or the session is ending (a close barrier).
    pub withdrawn_by_state: bool,
    /// The last completed turn, if the worker holds a receipt for it.
    pub completion: Option<CompletionFacts<'a>>,
}

#[derive(Clone, Copy, Debug)]
pub struct CompletionFacts<'a> {
    /// The turn's terminal ordinal.
    pub terminal_ordinal: Option<u64>,
    /// The ordinal at which the failed prompt was accepted.
    pub accepted_ordinal: u64,
    /// Newest event after which continuation was withdrawn.
    pub withdrawn_ordinal: Option<u64>,
    /// The newest prompt the worker accepted.
    pub latest_prompt_accepted_ordinal: Option<u64>,
    /// The newest turn the harness started on its own.
    pub last_harness_turn_started_ordinal: Option<u64>,
    /// The access-token hash the turn failed on, when it failed with an
    /// authentication failure that names one.
    pub auth_failure_token: Option<&'a str>,
}

/// The durable intent: what the worker still owes, whether or not it can
/// submit this instant. A cancellation, a control command or a context command
/// at or after the failed prompt, a newer prompt, or a turn the harness started
/// since all end it; a withdrawal before the failed prompt, such as a spawn's
/// model configure, does not. Terms that clear by themselves belong to the
/// submit gate, never here, so a child holding on this intent must not look
/// busy.
pub fn retry_intent<'a>(facts: &IntentFacts<'a>) -> Option<(u64, &'a str)> {
    if !facts.claude || facts.withdrawn_by_state {
        return None;
    }
    let completion = facts.completion?;
    let ordinal = completion.terminal_ordinal?;
    if completion
        .withdrawn_ordinal
        .is_some_and(|withdrawn| withdrawn >= completion.accepted_ordinal)
        || completion
            .latest_prompt_accepted_ordinal
            .is_some_and(|input| input > completion.accepted_ordinal)
        || completion
            .last_harness_turn_started_ordinal
            .is_some_and(|start| start > ordinal)
    {
        return None;
    }
    completion.auth_failure_token.map(|token| (ordinal, token))
}

/// What the worker knows about the retry of its failed turn.
#[derive(Clone, Copy, Debug)]
pub struct RetryFacts<'a> {
    /// The durable intent: the failed turn's terminal ordinal and the access
    /// token it was rejected on. `None` when the worker owes no retry.
    pub intent: Option<(u64, &'a str)>,
    /// The turn the caller learned of.
    pub expected: u64,
    /// The login the worker holds now.
    pub held: &'a str,
    /// Nothing delays a submit now (a checkpoint, a tool in flight).
    pub gate_open: bool,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum RetryDecision {
    Submit,
    /// The worker owes no retry: it was withdrawn, or the work moved on.
    NoIntent,
    /// The intent belongs to another turn.
    OtherTurn,
    /// The worker still holds the login the turn was rejected on.
    SameLogin,
    /// The submit gate is closed; the intent stays.
    Gate,
}

/// The worker is the only owner of an authentication-failed turn's retry: it
/// retries exactly once, on a login other than the rejected one, whichever
/// order the failure and the install arrive in.
pub fn retry_owner(facts: &RetryFacts<'_>) -> RetryDecision {
    let Some((ordinal, rejected)) = facts.intent else {
        return RetryDecision::NoIntent;
    };
    if ordinal != facts.expected {
        RetryDecision::OtherTurn
    } else if rejected == facts.held {
        RetryDecision::SameLogin
    } else if !facts.gate_open {
        RetryDecision::Gate
    } else {
        RetryDecision::Submit
    }
}

/// What the daemon knows of a failed turn when a parent asks whether the
/// child may be released. The worker's published view, the delivery state and
/// the reconciliation's conclusion all come from the one registry.
pub(crate) struct HoldFacts<'a> {
    /// Hash of the token the turn failed on.
    pub failed: Option<&'a str>,
    pub conclusion: Option<&'a LoginConclusion>,
    pub delivery: Option<LoginDeliveryState>,
    /// The worker's latest publication; `None` before it has published since
    /// it connected.
    pub view: Option<ViewFacts<'a>>,
    /// The session's actor is connected, so a first publication is coming.
    pub actor_connected: bool,
    /// The failed turn's ordinal.
    pub cause_ordinal: u64,
    /// The profile's login now.
    pub current: Option<&'a LoginFingerprint>,
}

#[derive(Clone, Copy)]
pub(crate) struct ViewFacts<'a> {
    pub observed_through: u64,
    /// The view is under the failed turn's profile.
    pub same_profile: bool,
    pub held: Option<&'a str>,
    pub retry_intent: Option<&'a str>,
}

/// Whether a staged login the provider refused is still the profile's.
pub fn staged_login_verdict(
    staged: &LoginFingerprint,
    current: Option<&LoginFingerprint>,
) -> LoginFailureVerdict {
    match current {
        Some(current) if current == staged => LoginFailureVerdict::Refused,
        Some(_) => LoginFailureVerdict::Renewed,
        None => LoginFailureVerdict::Unrefused {
            reason: "the current profile login could not be identified".into(),
        },
    }
}

/// The one verdict on a failed turn. No evidence for the session is unknown,
/// never a hold. The daemon never recomputes the worker's retry: it reads the
/// intent the worker published.
pub(crate) fn hold_verdict(facts: &HoldFacts<'_>) -> LoginFailureVerdict {
    use LoginFailureVerdict::*;
    if facts.delivery == Some(LoginDeliveryState::Pending) {
        return Deciding;
    }
    // A view that predates the failed turn cannot say whether the worker owes
    // its retry, and a connected actor that has published nothing since it
    // connected will. The first publication follows without any worker
    // action. A publication that carries no login, or one under another
    // profile (the session moved after the failure), is still a publication:
    // it resolves below, never here.
    if facts.view.map_or(facts.actor_connected, |view| {
        view.observed_through < facts.cause_ordinal
    }) {
        return Deciding;
    }
    // Only a view under the failed turn's profile speaks for its retry.
    let observed = facts.view.filter(|view| view.same_profile);
    let Some(conclusion) = facts.conclusion else {
        return Deciding;
    };
    let renewed = || {
        let Some(failed) = facts.failed else {
            return Renewed;
        };
        let Some(worker) = observed.filter(|view| view.retry_intent == Some(failed)) else {
            return Renewed;
        };
        // The delivery is no longer pending. Either the worker holds a login
        // other than the rejected one and will submit, or the delivery ended
        // without delivering and nothing else ends this.
        match worker.held {
            Some(held) if held != failed => RetryOwed,
            _ => Unrefused {
                reason: match &facts.delivery {
                    Some(LoginDeliveryState::Concluded { reason }) => {
                        format!("the renewed login was not delivered to the worker: {reason}")
                    }
                    _ => "no delivery of the renewed login to the worker is recorded".into(),
                },
            },
        }
    };
    if let (Some(failed), Some(LoginFingerprint::AccessToken(current))) =
        (facts.failed, facts.current)
        && failed != current
    {
        return renewed();
    }
    let verdict = match conclusion {
        LoginConclusion::Refused(refused) => staged_login_verdict(refused, facts.current),
        conclusion => conclusion.verdict(),
    };
    match verdict {
        Renewed => renewed(),
        verdict => verdict,
    }
}

/// A session's target and the publication generation at which it took its
/// present value. A target that is the same value at a later generation (it
/// left and came back) is not the same target.
#[derive(Debug, PartialEq, Eq)]
pub struct Stamped<'a, T> {
    pub target: &'a T,
    pub generation: u64,
}

impl<T> Clone for Stamped<'_, T> {
    fn clone(&self) -> Self {
        *self
    }
}

impl<T> Copy for Stamped<'_, T> {}

/// The session's target as the coordinator last consumed it.
#[derive(Debug, PartialEq, Eq)]
pub enum CurrentTarget<'a, T> {
    /// No publication has been consumed (a pass run without a coordinator).
    Unknown,
    /// The session is not in the consumed publication.
    NotTarget,
    Target(Stamped<'a, T>),
}

/// What changes a session's delivery entry.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
pub enum DeliveryChange {
    /// A pass registers the delivery it is about to make, or settles it
    /// because it has no login to deliver. It replaces what the session had,
    /// including the entry of a profile the session has left.
    Register,
    /// A pass records what became of its own delivery.
    Conclude,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
pub enum EntryUpdate {
    Replace,
    Keep,
}

/// Whether a pass changes a session's delivery entry. Passes run at once and
/// a pass can hold a target the session has since left, so the entry belongs
/// to whoever the one consumed publication says the session is with. A pass
/// registers only for the session's current target at its current generation,
/// and concludes only the entry that is its own (same target, same
/// generation). This is the one rule for every change to the entry, taken
/// under the registry's lock.
pub fn delivery_entry_update<T: PartialEq>(
    change: DeliveryChange,
    entry: Option<Stamped<'_, T>>,
    current: CurrentTarget<'_, T>,
    pass: Stamped<'_, T>,
) -> EntryUpdate {
    let allowed = match change {
        DeliveryChange::Register => match current {
            CurrentTarget::Unknown => true,
            CurrentTarget::NotTarget => false,
            CurrentTarget::Target(current) => current == pass,
        },
        DeliveryChange::Conclude => entry == Some(pass),
    };
    if allowed {
        EntryUpdate::Replace
    } else {
        EntryUpdate::Keep
    }
}

/// How a session's record reads, for the reason a session is skipped.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Default)]
pub enum RecordFacts {
    #[default]
    Present,
    Absent,
    OtherProfile,
    Disconnected,
    NotPollable,
}

/// What is known about a session a credential sync would use. Every field is
/// read from the daemon's one committed state, in one owner read.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct TargetFacts {
    pub record: RecordFacts,
    /// A close is in progress or recorded.
    pub closing: bool,
    /// A lifecycle operation owns the worker.
    pub worker_owned: bool,
    /// The session is in the pollable set the targets were published from.
    pub listed: bool,
    /// The session's Move record differs from the committed one.
    pub move_changed: bool,
    /// An in-place Move holds the staged credentials.
    pub move_fenced: bool,
    /// The environment owner, an ancestor, or the configuration the target
    /// was published from changed.
    pub records_changed: bool,
    pub profile_missing: bool,
    /// The remote staged home's ownership was observed and allows this sync.
    pub ownership_current: bool,
    /// The target is in the published list.
    pub published: bool,
}

impl TargetFacts {
    /// A session in good standing: every check passes.
    pub fn current() -> Self {
        Self {
            record: RecordFacts::Present,
            closing: false,
            worker_owned: false,
            listed: true,
            move_changed: false,
            move_fenced: false,
            records_changed: false,
            profile_missing: false,
            ownership_current: true,
            published: true,
        }
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
pub enum Deferral {
    RecordAbsent,
    OtherProfile,
    Disconnected,
    NotPollable,
    Closing,
    WorkerOwned,
    NotListed,
    MoveChanged,
    MoveFenced,
    RecordsChanged,
    ProfileMissing,
    OwnershipUnconfirmed,
    Unpublished,
    NoOwner,
}

impl Deferral {
    pub fn reason(self) -> &'static str {
        match self {
            Self::RecordAbsent => "session record is absent",
            Self::OtherProfile => "session changed profiles",
            Self::Disconnected => "session is disconnected",
            Self::NotPollable => "session has no pollable worker",
            Self::Closing => "session is closing",
            Self::WorkerOwned => "lifecycle operation owns the worker",
            Self::NotListed => "session is not in the pollable set",
            Self::MoveChanged => "the session's Move changed",
            Self::MoveFenced => "an in-place Move holds the session's credentials",
            Self::RecordsChanged => "the session's records or configuration changed",
            Self::ProfileMissing => "profile is missing",
            Self::OwnershipUnconfirmed => "the staged home's ownership is not confirmed",
            Self::NoOwner => "no daemon owner says the session is current",
            Self::Unpublished => {
                "no published credential target for this worker's staged home and route"
            }
        }
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum TargetAdmission {
    Admit,
    Defer(Deferral),
}

impl TargetAdmission {
    pub fn is_admitted(self) -> bool {
        self == Self::Admit
    }
}

/// Whether the session is still the one a published target describes. The
/// session's own facts, and whether a lifecycle completed since.
pub fn session_admission(facts: &TargetFacts) -> TargetAdmission {
    let deferral = match facts.record {
        RecordFacts::Absent => Deferral::RecordAbsent,
        RecordFacts::OtherProfile => Deferral::OtherProfile,
        RecordFacts::Disconnected => Deferral::Disconnected,
        RecordFacts::NotPollable => Deferral::NotPollable,
        RecordFacts::Present if facts.closing => Deferral::Closing,
        RecordFacts::Present if facts.worker_owned => Deferral::WorkerOwned,
        RecordFacts::Present if !facts.listed => Deferral::NotListed,
        RecordFacts::Present if facts.move_changed => Deferral::MoveChanged,
        RecordFacts::Present if facts.move_fenced => Deferral::MoveFenced,
        RecordFacts::Present if facts.records_changed => Deferral::RecordsChanged,
        RecordFacts::Present => return TargetAdmission::Admit,
    };
    TargetAdmission::Defer(deferral)
}

/// Whether a sync with no daemon owner to ask may use a session. It may not:
/// nothing says the session is still the one the target describes, so nothing
/// is minted or reconciled. Only an explicit test fixture, which says whether
/// its sessions are current, is admitted.
pub fn ownerless_admission(fixture_current: Option<bool>) -> TargetAdmission {
    match fixture_current {
        None => TargetAdmission::Defer(Deferral::NoOwner),
        Some(true) => TargetAdmission::Admit,
        Some(false) => TargetAdmission::Defer(Deferral::NotListed),
    }
}

/// Whether a sync may use the session's connection now. A job that finds the
/// answer `Defer` leaves the session for the next cycle.
pub fn target_admission(facts: &TargetFacts) -> TargetAdmission {
    match session_admission(facts) {
        TargetAdmission::Admit if facts.profile_missing => {
            TargetAdmission::Defer(Deferral::ProfileMissing)
        }
        TargetAdmission::Admit if !facts.ownership_current => {
            TargetAdmission::Defer(Deferral::OwnershipUnconfirmed)
        }
        TargetAdmission::Admit if !facts.published => TargetAdmission::Defer(Deferral::Unpublished),
        admission => admission,
    }
}

#[cfg(test)]
mod model;
