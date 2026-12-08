//! Decisions for who may refresh a shared login, when, and which copy of it
//! may replace a stored one. Callers perform the effects: they read the login,
//! take the destination lock, spend the refresh token and write the file. Each
//! function reads the facts it is given and nothing else: no I/O, no clock.
//!
//! * [`refresh_decision`] and [`RefreshRule`]: is this login due, and given a
//!   handoff and a reread under the lock, should this process wait, defer,
//!   take the lock, reuse another process's renewal, or spend the token?
//! * [`install_outcome`]: does an incoming copy replace the stored one?
//! * [`lock_slot`]: which locks guard a credential slot, and who else takes them.
//! * [`renewal_wake`] and [`needs_grant_task`]: when the daemon looks again, and
//!   which profiles it must keep renewed.
//!
//! The model in `refresh_machine/model.rs` runs the same functions under every
//! ordering of daemon and worker crashes, lost replies, concurrent refreshers,
//! provider token rotation and the person's own CLI. See
//! `.agents/plans/model-checked-login-sync.md`.

use std::path::{Path, PathBuf};
use std::time::Duration;

use anyhow::{Context, Result};

use super::{CredentialSnapshot, SyncAction, credential_holds_refresh_token, reconcile};
use crate::config::HarnessKind;

#[cfg(test)]
mod model;

// ---------------------------------------------------------------------------
// Which copy replaces the stored login
// ---------------------------------------------------------------------------

/// Who owns the destination file, which decides what may replace it.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
pub enum InstallPolicy {
    /// The profile's own login: only a strictly newer copy replaces it, and a
    /// copy without a refresh token never replaces one that has it, because
    /// that would drop the grant the daemon alone refreshes. Where copies omit
    /// the refresh token (Claude), only a copy holding one replaces it at all,
    /// so a host without a login (after a logout) is not handed a stripped
    /// session copy nothing can renew.
    Canonical,
    /// A harness's copy of the login. Also replaced by a same-expiry copy
    /// without a refresh token, which is how a copy staged before the daemon
    /// became the only refresher converges (#1490).
    SessionCopy,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
pub enum InstallOutcome {
    Replace,
    Keep,
}

/// Whether `incoming` replaces `current` under `policy`. Every installer asks
/// this with the destination read again under its lock.
pub fn install_outcome(
    policy: InstallPolicy,
    kind: HarnessKind,
    current: (&CredentialSnapshot, &[u8]),
    incoming: (&CredentialSnapshot, &[u8]),
) -> InstallOutcome {
    if replaces(policy, kind, current, incoming) {
        InstallOutcome::Replace
    } else {
        InstallOutcome::Keep
    }
}

fn replaces(
    policy: InstallPolicy,
    kind: HarnessKind,
    current: (&CredentialSnapshot, &[u8]),
    incoming: (&CredentialSnapshot, &[u8]),
) -> bool {
    if reconcile(current.0, incoming.0) == SyncAction::Pull {
        let incoming_holds_grant = credential_holds_refresh_token(kind, incoming.1);
        return policy == InstallPolicy::SessionCopy
            || incoming_holds_grant
            || (!kind.copies_omit_refresh_token()
                && !credential_holds_refresh_token(kind, current.1));
    }
    policy == InstallPolicy::SessionCopy
        && kind == HarnessKind::Claude
        && !credential_holds_refresh_token(kind, incoming.1)
        && current.0.present
        && current.0.freshness_epoch_ms.is_some()
        && current.0.freshness_epoch_ms == incoming.0.freshness_epoch_ms
        && current.0.fingerprint != incoming.0.fingerprint
}

// ---------------------------------------------------------------------------
// When a login is due, and who spends its refresh token
// ---------------------------------------------------------------------------

/// How far ahead of its expiry a harness's login is refreshed. One rule per
/// harness; [`HarnessKind::refresh_rule`] names it.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct RefreshRule {
    /// The refresh lead when the login's life is unknown or short.
    pub minimum_lead_ms: i64,
    /// When set, the lead is at least the login's life divided by this.
    pub lifetime_divisor: Option<i64>,
    /// The resolution of the harness's own arithmetic: Kimi and Muse count
    /// seconds, so the lead is rounded down to whole seconds.
    pub unit_ms: i64,
    /// Whether a login with exactly `lead` left is due (Claude), or only one
    /// with less (Codex, Kimi, Muse).
    pub inclusive: bool,
    /// The caller needs a token it can use now (a usage request), not a
    /// renewal ahead of expiry: a login read that is not due is then used when
    /// its access token is usable, refreshable or not.
    pub use_now: bool,
}

/// Claude access tokens last 8 hours (observed: `expiresAt` is the issue time
/// plus 8 h). The daemon refreshes when less than half of that remains, which
/// leaves every session copy, none of which can refresh, 4 hours of valid token
/// while no daemon runs (#1490).
pub const CLAUDE_GRANT_REFRESH_LEAD: Duration = Duration::from_secs(4 * 60 * 60);

/// Shortest gap to expiry the daemon leaves a Codex login sitting at. A token
/// with a long life gets a proportionally wider margin, because the poll
/// interval buys nothing once the whole life is short.
const CODEX_MINIMUM_REFRESH_MARGIN: Duration = Duration::from_secs(60 * 60);

/// Kimi refreshes when half its life or five minutes remain, whichever is more.
const KIMI_MINIMUM_REFRESH_MARGIN: Duration = Duration::from_secs(300);

/// Muse refreshes this long before the recorded expiry. It spans two quota
/// polls, so the credential sync hands the new login to running sessions
/// before their copies run out and have to spend the same refresh token
/// themselves.
const MUSE_REFRESH_AHEAD: Duration = Duration::from_secs(20 * 60);

impl RefreshRule {
    /// A login is due once it has expired. The rule of a usage request, which
    /// needs a valid token now and renews no earlier.
    pub const AT_EXPIRY: Self = Self {
        minimum_lead_ms: 0,
        lifetime_divisor: None,
        unit_ms: 1,
        inclusive: true,
        use_now: true,
    };

    /// The milliseconds ahead of expiry at which a login whose access token
    /// lives `lifetime_ms` is due.
    pub fn lead_ms(self, lifetime_ms: Option<i64>) -> i64 {
        let fraction = self.lifetime_divisor.map_or(0, |divisor| {
            let unit = self.unit_ms.max(1);
            lifetime_ms.unwrap_or_default() / unit / divisor.max(1) * unit
        });
        self.minimum_lead_ms.max(fraction)
    }
}

impl HarnessKind {
    /// The harnesses the daemon refreshes ahead of expiry, and their rule.
    /// Grok, Antigravity and OpenCode refresh their own logins on demand.
    pub fn refresh_rule(self) -> Option<RefreshRule> {
        let ms = |duration: Duration| i64::try_from(duration.as_millis()).unwrap_or(i64::MAX);
        match self {
            Self::Claude => Some(RefreshRule {
                minimum_lead_ms: ms(CLAUDE_GRANT_REFRESH_LEAD),
                lifetime_divisor: None,
                unit_ms: 1,
                inclusive: true,
                use_now: false,
            }),
            Self::Codex => Some(RefreshRule {
                minimum_lead_ms: ms(CODEX_MINIMUM_REFRESH_MARGIN),
                lifetime_divisor: Some(10),
                unit_ms: 1,
                inclusive: false,
                use_now: false,
            }),
            Self::Kimi => Some(RefreshRule {
                minimum_lead_ms: ms(KIMI_MINIMUM_REFRESH_MARGIN),
                lifetime_divisor: Some(2),
                unit_ms: 1000,
                inclusive: false,
                use_now: false,
            }),
            Self::Muse | Self::MuseNative => Some(RefreshRule {
                minimum_lead_ms: ms(MUSE_REFRESH_AHEAD),
                lifetime_divisor: None,
                unit_ms: 1000,
                inclusive: false,
                use_now: false,
            }),
            Self::Grok | Self::Antigravity | Self::OpenCode | Self::Dsh | Self::Mcode => None,
        }
    }
}

/// What the provider (or the harness's own check) said about the access token
/// of the login that was read.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
pub enum Refusal {
    /// Nothing says the token was refused.
    None,
    /// This token was refused: refresh it whatever its expiry.
    Refused,
    /// A refusal named a token that has since been replaced. Another process
    /// already renewed it, whatever the new token's expiry.
    Superseded,
}

/// What a refresher knows about the login it read.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct GrantFacts {
    /// Whether this process could spend the login's refresh token.
    pub refreshable: bool,
    /// When the access token stops working, in epoch milliseconds.
    pub expires_at_ms: Option<i64>,
    /// How long the access token lived when it was issued, when known.
    pub lifetime_ms: Option<i64>,
    pub refusal: Refusal,
    /// Whether the login holds an access token at all.
    pub access_present: bool,
    /// A fingerprint of what the exchange sends for this login: its refresh
    /// token, and for Claude also the client ID and scopes.
    pub refresh_fingerprint: Option<u64>,
    /// The exchange the provider refused (HTTP 400, 401 or 403, or Claude
    /// Code's warning that it was consumed), as the one refresher of this
    /// login slot has recorded it. Sending it again can only be refused again,
    /// until the stored login changes.
    pub refused_fingerprint: Option<u64>,
}

/// A fingerprint of a refresh token that is safe to keep in memory and logs.
pub fn refresh_token_fingerprint(token: &str) -> u64 {
    use sha2::{Digest, Sha256};
    let digest = Sha256::digest(token.as_bytes());
    u64::from_be_bytes(
        digest[..8]
            .try_into()
            .expect("a SHA-256 digest has 32 bytes"),
    )
}

impl GrantFacts {
    /// The access token can still be used at `now_ms`: there is one, it has not
    /// expired, and it is not one that was refused. A login that cannot be
    /// refreshed can still be used while this holds.
    fn access_usable(&self, now_ms: i64) -> bool {
        self.access_present
            && self.refusal != Refusal::Refused
            && self
                .expires_at_ms
                .is_none_or(|expires_at| expires_at > now_ms)
    }

    /// This login's refresh token is the one the provider refused.
    fn refresh_already_refused(&self) -> bool {
        self.refresh_fingerprint.is_some() && self.refresh_fingerprint == self.refused_fingerprint
    }
}

/// The epoch time at which the login becomes due, or `None` when this process
/// cannot refresh it or it names no expiry.
pub fn refresh_due_at(rule: RefreshRule, facts: &GrantFacts) -> Option<i64> {
    if !facts.refreshable {
        return None;
    }
    let due_at = facts
        .expires_at_ms?
        .saturating_sub(rule.lead_ms(facts.lifetime_ms));
    Some(if rule.inclusive {
        due_at
    } else {
        due_at.saturating_add(1)
    })
}

/// Whether a refresh is due at `now_ms`: refused, or inside the lead.
fn due(rule: RefreshRule, facts: &GrantFacts, now_ms: i64) -> bool {
    facts.refreshable
        && (facts.refusal == Refusal::Refused
            || refresh_due_at(rule, facts).is_some_and(|due_at| due_at <= now_ms))
}

/// Whether the daemon's handoff is waiting for its work to drain.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
pub enum Admission {
    Open,
    Draining,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
pub enum DeferReason {
    /// A handoff is waiting: a renewal that has not begun does not delay it,
    /// and the next daemon decides again from the file.
    HandoffDraining,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum RefreshDecision {
    /// Nothing to spend: no refresh token, or enough life left. The login
    /// becomes due at `due_at_ms` when it names one.
    Wait { due_at_ms: Option<i64> },
    /// Due, but not now.
    Defer(DeferReason),
    /// Due: take the destination lock, read the login again, and decide again.
    Lock,
    /// Another process renewed it while this one waited for the lock.
    Reuse,
    /// Spend the refresh token.
    Exchange,
    /// Due, but the provider already refused this login's refresh token:
    /// spending it again cannot succeed. Nothing is exchanged until the stored
    /// login changes (or the daemon restarts, which forgets the refusal).
    Refused,
}

/// Decide what a refresher does. `first` is the login read before the lock;
/// `reread` is the login read again once the destination lock is held (`None`
/// before it is). Only the reread may spend a refresh token: the first reading
/// can be as old as the wait for the lock.
pub fn refresh_decision(
    rule: RefreshRule,
    first: &GrantFacts,
    now_ms: i64,
    admission: Admission,
    reread: Option<&GrantFacts>,
) -> RefreshDecision {
    let wait = |facts: &GrantFacts| RefreshDecision::Wait {
        due_at_ms: refresh_due_at(rule, facts),
    };
    let Some(locked) = reread else {
        return if !due(rule, first, now_ms) {
            // A caller that needs a usable token takes the login it read when
            // its access token serves, whether or not it can be refreshed and
            // whether or not it names an expiry.
            if rule.use_now && first.access_usable(now_ms) {
                RefreshDecision::Reuse
            } else {
                wait(first)
            }
        } else if first.refresh_already_refused() {
            RefreshDecision::Refused
        } else if admission == Admission::Draining {
            RefreshDecision::Defer(DeferReason::HandoffDraining)
        } else {
            RefreshDecision::Lock
        };
    };
    if !locked.refreshable {
        // Another writer replaced the login with one that cannot be refreshed
        // (an access token alone). If it is usable it is what the caller was
        // waiting for; otherwise there is nothing here to renew.
        if due(rule, first, now_ms) && locked.access_usable(now_ms) {
            RefreshDecision::Reuse
        } else {
            RefreshDecision::Wait { due_at_ms: None }
        }
    } else if locked.refusal == Refusal::Superseded {
        RefreshDecision::Reuse
    } else if due(rule, locked, now_ms) {
        if locked.refresh_already_refused() {
            RefreshDecision::Refused
        } else {
            RefreshDecision::Exchange
        }
    } else if due(rule, first, now_ms) {
        RefreshDecision::Reuse
    } else {
        wait(locked)
    }
}

/// Whether a renewal left a new login: a child that reports failure after it
/// persisted the new login still renewed it (the exchange spent the token), and
/// one that reports success but left the same access token did not.
pub fn exchange_renewed(before_access: Option<&str>, after_access: &str) -> bool {
    before_access != Some(after_access)
}

// ---------------------------------------------------------------------------
// When the daemon looks again, and whose login it must keep renewed
// ---------------------------------------------------------------------------

/// What the last check of one profile's login found, for [`renewal_wake`].
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
pub enum RenewalState {
    /// The profile has no renewable login in this daemon: only a changed
    /// request can alter that.
    NotApplicable,
    /// The login becomes due at this epoch time.
    Due { at_ms: i64 },
    /// No login or refresh token yet, no readable expiry, a deferral or a
    /// failed renewal.
    Unscheduled,
}

/// How long the renewal task sleeps before it reads the login again. `None`
/// sleeps until the request changes. The wait never exceeds `recheck`, so a
/// login replaced behind its back is seen within one interval.
pub fn renewal_wake(
    state: RenewalState,
    now_ms: i64,
    recheck: Duration,
    minimum: Duration,
) -> Option<Duration> {
    match state {
        RenewalState::NotApplicable => None,
        RenewalState::Due { at_ms } => Some(
            Duration::from_millis(at_ms.saturating_sub(now_ms).max(0) as u64)
                .max(minimum)
                .min(recheck),
        ),
        RenewalState::Unscheduled => Some(recheck),
    }
}

/// Whether a profile needs the daemon's own grant-renewal task. Session copies
/// of a Claude login hold no refresh token, so the grant must stay renewed
/// while any such copy lives, whether or not the profile is enabled.
pub fn needs_grant_task(kind: HarnessKind, enabled: bool, live_copy: bool) -> bool {
    kind.copies_omit_refresh_token() && (enabled || live_copy)
}

// ---------------------------------------------------------------------------
// Which locks guard a credential slot
// ---------------------------------------------------------------------------

/// How long a lock acquisition waits.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum LockWait {
    /// Until the lock is free.
    Unbounded,
    /// At most this long.
    Within(Duration),
    /// The caller's shared budget for every lock of the slot (Claude).
    Shared,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum LockStep {
    /// A proper-lockfile directory lock.
    Directory {
        path: PathBuf,
        wait: LockWait,
        stale_after: Duration,
        heartbeat: Duration,
        /// A file that must exist before the directory lock is taken, whose
        /// parent is created too.
        sentinel: Option<PathBuf>,
    },
    /// An OS advisory lock on a file.
    OsFile { path: PathBuf, wait: LockWait },
}

impl LockStep {
    pub fn path(&self) -> &Path {
        match self {
            Self::Directory { path, .. } | Self::OsFile { path, .. } => path,
        }
    }
}

/// What the native harness does about the slot's locks.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum NativeLocking {
    /// The harness never takes Mjolnir's locks, and none Mjolnir could take.
    None,
    /// The harness takes the same locks around its whole refresh, so a native
    /// refresh and Mjolnir's cannot overlap.
    SameLocks,
    /// The harness takes a different lock, and only while it commits the file:
    /// never during the token exchange, and not the lock Mjolnir takes. Two
    /// processes can spend one refresh token, and a Mjolnir write is not
    /// excluded from the harness's commit. Codex 0.170.0 (`auth.json.lock`,
    /// `.agents/docs/login-model/codex-auth-behaviour.md`).
    ///
    /// This is a record, and nothing takes the lock: a hold that runs long
    /// (queueing, a flush, a comparison) makes a native commit give up after
    /// `wait` and drop a grant it already spent, which costs far more than the
    /// microsecond window the lock would close (#1839).
    CommitOnly {
        lock: PathBuf,
        /// How long the harness waits for the lock before it gives up and
        /// drops the login it just obtained.
        wait: Duration,
    },
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct LockSpec {
    /// The directory that names the slot: every alias of one home resolves to
    /// it, so every alias contends for the same locks.
    pub home: PathBuf,
    /// The locks Mjolnir takes, in the order it takes them.
    pub steps: Vec<LockStep>,
    pub native: NativeLocking,
}

/// Codex polls its commit lock every 10 ms for 5 s, then fails with "credential
/// commit lock timed out" (`storage_commit.rs`, Codex 0.170.0).
const CODEX_COMMIT_LOCK_WAIT: Duration = Duration::from_secs(5);

pub(super) const KIMI_LOCK_HEARTBEAT_INTERVAL: Duration = Duration::from_secs(1);
pub(super) const KIMI_LOCK_STALE_AFTER: Duration = Duration::from_secs(10);
pub(super) const KIMI_LOCK_WAIT: Duration = Duration::from_secs(60);

/// The locks of the slot whose credential file sits in `canonical_dir` (the
/// canonicalized directory of the marker).
pub fn lock_slot(kind: HarnessKind, canonical_dir: &Path) -> Result<LockSpec> {
    let dir = canonical_dir.to_owned();
    Ok(match kind {
        HarnessKind::Claude => {
            // Claude 2.1.312 takes these proper-lockfile directory locks in
            // this order during refresh (explicit auth login does not).
            // Preserve the refresh protocol's 60s stale / 5s heartbeat and
            // Mjolnir's existing shared acquisition budget.
            let mut legacy = dir.as_os_str().to_os_string();
            legacy.push(".lock");
            let directory = |path: PathBuf| LockStep::Directory {
                path,
                wait: LockWait::Shared,
                stale_after: Duration::from_secs(60),
                heartbeat: Duration::from_secs(5),
                sentinel: None,
            };
            LockSpec {
                steps: vec![
                    directory(dir.join(".oauth_refresh.lock")),
                    directory(PathBuf::from(legacy)),
                ],
                home: dir,
                native: NativeLocking::SameLocks,
            }
        }
        HarnessKind::Kimi => {
            // Kimi Code uses proper-lockfile on oauth/kimi-code (native stale:
            // 5s). Preserve Mjolnir's existing 10s abandonment threshold and 1s
            // heartbeat; frequent beats keep our live lease inside the CLI's
            // shorter break window.
            let home = dir
                .parent()
                .context("Kimi credentials have no home")?
                .to_owned();
            let oauth = home.join("oauth");
            LockSpec {
                steps: vec![LockStep::Directory {
                    path: oauth.join("kimi-code.lock"),
                    wait: LockWait::Within(KIMI_LOCK_WAIT),
                    stale_after: KIMI_LOCK_STALE_AFTER,
                    heartbeat: KIMI_LOCK_HEARTBEAT_INTERVAL,
                    sentinel: Some(oauth.join("kimi-code")),
                }],
                home,
                native: NativeLocking::SameLocks,
            }
        }
        HarnessKind::Muse | HarnessKind::MuseNative => {
            // Muse serializes auth.json writes with an exclusive OS lock on
            // .auth.json.lock (native acquisition waits up to 5s). Preserve
            // Mjolnir's existing 10s acquisition budget.
            LockSpec {
                steps: vec![LockStep::OsFile {
                    path: dir.join(".auth.json.lock"),
                    wait: LockWait::Within(Duration::from_secs(10)),
                }],
                home: dir,
                native: NativeLocking::SameLocks,
            }
        }
        _ => {
            let native = if kind == HarnessKind::Codex {
                NativeLocking::CommitOnly {
                    lock: dir.join("auth.json.lock"),
                    wait: CODEX_COMMIT_LOCK_WAIT,
                }
            } else {
                NativeLocking::None
            };
            LockSpec {
                steps: vec![LockStep::OsFile {
                    path: dir.join(".mj-auth.lock"),
                    wait: LockWait::Unbounded,
                }],
                home: dir,
                native,
            }
        }
    })
}
