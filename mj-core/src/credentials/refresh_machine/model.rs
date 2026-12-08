//! Bounded model of one profile's shared login: who refreshes it, who may
//! replace the stored copy, and what a crash or a lost reply leaves behind.
//!
//! The provider rotates a single-use refresh token: spending the latest one
//! returns a new grant, spending any other revokes the family. A grant is a
//! `(family, stamp)` pair; stamps rise with every issue, so freshness orders
//! the copies of one family and says nothing about families.
//!
//! Every decision the production code makes with the pure functions of
//! `refresh_machine` is made here with the same functions, on the bytes real
//! credential files have for the harness under test: `refresh_decision`,
//! `refresh_due_at`, `install_outcome`, `lock_slot`, `renewal_wake`,
//! `needs_grant_task`, `credential_copy_for_harness` and `reconcile`. Mutants
//! replace one decision with the defect a past fix removed.
//!
//! Actors, each its own process: two daemons sharing one home (the second
//! only refreshes), the person's own CLI, the session's worker and the harness
//! in it, and the provider. Each cross-process request takes effect at its
//! receiver in one step and sits in flight until a reply step delivers it or a
//! lost-reply or crash step drops it. A crash drops every volatile fact of the
//! process and keeps the files, the provider's state and the locks that outlive
//! their holder.
//!
//! Third-party behaviour is a parameter of the harness under test, from
//! `lock_slot` (who takes which lock) and `copies_omit_refresh_token` (who
//! holds a refresh token), or of the scenario (single-use rotation).
//!
//! One renewal owner per login slot: the scheduled check and the usage query
//! (`WakeUsage`) are two ways into the same `Wanting`, `Locked` and `Decide`
//! steps of a daemon, and read and write the same record of the refresh token
//! the provider refused (`owner_refused`), which a restart forgets.
//!
//! Not modelled, and why: the lock wait budgets and stale thresholds (time
//! only passes through `Tick`; a holder that died is replaced by
//! `BreakStale`); the second half of a push after a pull (a later pass does
//! it); Claude's own child process (the exchange runs in the daemon's actor,
//! so a daemon crash cuts it, which is the worst case); who delivers a
//! renewed login to sessions in time (L2's model).
use std::collections::HashMap;
use std::path::Path;
use std::sync::{Arc, Mutex};

use serde_json::json;
use stateright::{Checker, Model, Property};

use super::*;
use crate::config::HarnessKind;
use crate::credentials::{
    CredentialSnapshot, SyncAction, credential_copy_for_harness, reconcile as reconcile_copies,
};

const REFRESHERS: usize = 3;
/// The person's own CLI: a refresher that is no daemon.
const CLI: usize = 2;
/// Ticks the clock may move: a login renewed at the first is due again by
/// the second.
const MAX_NOW: u8 = 2;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Mutant {
    None,
    /// c94c68c0f, 84f4abdaa: session copies keep the refresh token, so a copy
    /// and the daemon both spend it.
    CopiesKeepRefreshToken,
    /// d8f21f06f: the refresher decides from the reading before the lock.
    NoRereadUnderLock,
    /// d8f21f06f: aliases of one home do not share a lock.
    LockKeyedByAlias,
    /// d8f21f06f: an install decides from a reading made before the wait.
    InstallWithoutReread,
    /// An adopt ignores freshness.
    AdoptsOlderCopy,
    /// e6cbd4100: a stripped copy replaces a logged-out host's login.
    CanonicalAdoptsStrippedCopy,
    /// Before e6cbd4100: the host never adopts a session's newer grant.
    CanonicalNeverAdoptsCopies,
    /// 04411db4d: a renewal holds no handoff admission.
    RenewalIgnoresAdmission,
    /// eebac5bf2: a deadline of mj's own abandons an exchange after the spend.
    ExchangeDeadline,
    /// 3627ff9b4: a disabled profile with a live copy has no renewer.
    NoRenewerForLiveCopies,
    /// 7ad7920cd: a renewal drops the profile's next check.
    RenewalDropsSchedule,
    /// 11b72d272: the due rule never fires before expiry has passed.
    DueRuleNeverFires,
    /// A deferral for a handoff is reported as a login to redo.
    DeferralReportedAsSignIn,
    /// The renewal task forgets which refresh token the provider refused, and
    /// sends it again (#1832).
    RetriesRefusedToken,
    /// The usage query renews on its own, without the slot's refusal record.
    UsagePathBypassesOwner,
    /// The unlocked first read does not go through the same decision as the
    /// reread: a valid replacement found there fails the usage query.
    FirstReadRejectsReplacement,
    /// A valid login without a refresh token, written by another process, is
    /// not reused: the usage query that waited for the lock fails.
    RejectsAccessOnlyReplacement,
    /// A login that is confirmed missing leaves the record of its refusal.
    VanishedLoginKeepsRecord,
    /// A check that could not read the stored login ends the record, although
    /// the refused token may be stored still.
    UnreadableLoginClearsRecord,
    /// A caller dropped while the exchange runs takes the record of its outcome
    /// with it: the exchange's own work does not record.
    CancellationDropsRecord,
    /// A server error is recorded as a refusal, and the login is reported as
    /// refused.
    ServerErrorStopsRenewal,
    /// A new login leaves the sign-in notice of the old one standing.
    NoticeSurvivesLogin,
    /// The decision under the lock is judged at the time the refresher
    /// decided to wait for it, not at the time it read the login. The wait is
    /// the slot's and the lock's together: the model has one `Wanting` step
    /// for both.
    StaleClock,
    /// The proposed `auth.json.lock` hold spans the read from the worker.
    CommitLockAcrossIo,
    /// The install flushes its replacement file and the directory while it
    /// holds `auth.json.lock`.
    FlushInsideCommitLock,
    /// The install takes `auth.json.lock` before it is queued for the blocking
    /// thread that does the write.
    CommitLockBeforeQueue,
}

/// Whether Mjolnir also takes the harness's own commit lock (Codex's
/// `auth.json.lock`), and for how long. Production takes none, and `Local` is
/// guidance for a design not taken (#1839): the property
/// `commit_lock_is_never_held_across_io` and its mutants say what such a hold
/// must never include (another process's reply, a queue for a blocking thread,
/// a flush), because Codex gives up on its commit after 5 s and drops a grant
/// it has already spent.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum CommitLock {
    NotTaken,
    /// One read-compare-write of the stored file.
    Local,
}

/// One grant: a login a provider issued.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash, PartialOrd, Ord)]
struct Grant {
    family: u8,
    /// Strictly rising with every issue, across families.
    stamp: u8,
    /// The tick at which it was issued.
    tick: u8,
    /// Whether the file holds the refresh token.
    refresh: bool,
}

/// The fingerprint a renewal owner keeps of a grant's refresh token: through
/// the same function production uses.
fn refresh_fingerprint(grant: Grant) -> u64 {
    refresh_token_fingerprint(&format!("refresh-{}-{}", grant.family, grant.stamp))
}

const fn bit(stamp: u8) -> u16 {
    1 << stamp
}

/// What the harness under test is, and the numbers its files need.
#[derive(Clone)]
struct Env {
    kind: HarnessKind,
    /// How long an access token lives.
    life_ms: i64,
    /// The time one tick moves: enough for a login to become due.
    tick_ms: i64,
    /// The provider rotates the refresh token on every spend.
    rotates: bool,
    /// The lock table entry for each refresher's view of the home.
    lock_of: [usize; REFRESHERS],
    /// A holder's death leaves its lock behind (directory locks).
    stale_on_crash: bool,
    native: NativeLocking,
    rule: Option<RefreshRule>,
}

const CANONICAL_DIR: &str = "/profile/home/credentials";
const ALIAS_DIR: &str = "/alias/home/credentials";

impl Env {
    fn new(kind: HarnessKind, mutant: Mutant) -> Self {
        let life_ms = match kind {
            HarnessKind::Claude => 8 * 3600 * 1000,
            HarnessKind::Codex => 10 * 24 * 3600 * 1000,
            HarnessKind::Kimi => 900 * 1000,
            _ => 3600 * 1000,
        };
        let rule = kind.refresh_rule();
        let lead = rule.map_or(0, |rule| rule.lead_ms(Some(life_ms)));
        let spec = lock_slot(kind, Path::new(CANONICAL_DIR)).expect("a lock slot");
        let aliased = lock_slot(kind, Path::new(ALIAS_DIR)).expect("a lock slot");
        let mut lock_of = [0; REFRESHERS];
        if mutant == Mutant::LockKeyedByAlias {
            // The second daemon names the home by an alias, and the lock slot
            // is keyed by the name instead of by the resolved directory.
            assert_ne!(spec.steps[0].path(), aliased.steps[0].path());
            lock_of[1] = 1;
        }
        Self {
            kind,
            life_ms,
            // A login issued at tick 0 is due by tick 1, even with the stamp
            // offsets that keep freshness strictly ordered.
            tick_ms: life_ms - lead + 16_000,
            rotates: true,
            lock_of,
            stale_on_crash: spec
                .steps
                .iter()
                .any(|step| matches!(step, LockStep::Directory { .. })),
            native: spec.native,
            rule,
        }
    }

    fn expiry_ms(&self, grant: Grant) -> i64 {
        self.tick_ms * i64::from(grant.tick) + self.life_ms + i64::from(grant.stamp) * 1000
    }

    fn bytes(&self, grant: Grant) -> Vec<u8> {
        let freshness = self.tick_ms * i64::from(grant.tick) + i64::from(grant.stamp) * 1000;
        let access = format!("access-{}-{}", grant.family, grant.stamp);
        let refresh = format!("refresh-{}-{}", grant.family, grant.stamp);
        let rfc3339 = |ms: i64| {
            chrono::DateTime::from_timestamp_millis(ms)
                .expect("a timestamp")
                .to_rfc3339_opts(chrono::SecondsFormat::Secs, true)
        };
        let document = match self.kind {
            HarnessKind::Claude => {
                let mut oauth = json!({
                    "accessToken": access,
                    "expiresAt": self.expiry_ms(grant),
                });
                if grant.refresh {
                    oauth["refreshToken"] = json!(refresh);
                }
                json!({ "claudeAiOauth": oauth })
            }
            HarnessKind::Codex => json!({
                "auth_mode": "chatgpt",
                "tokens": { "access_token": access, "refresh_token": refresh },
                "last_refresh": rfc3339(freshness),
            }),
            HarnessKind::Kimi => json!({
                "access_token": access,
                "refresh_token": refresh,
                "expires_at": self.expiry_ms(grant) / 1000,
                "expires_in": self.life_ms / 1000,
            }),
            _ => json!({
                "providers": { "meta": {
                    "access_token": access,
                    "refresh_token": refresh,
                    "expires_at": self.expiry_ms(grant) / 1000,
                } }
            }),
        };
        serde_json::to_vec(&document).expect("credential JSON")
    }

    fn now_ms(&self, tick: u8) -> i64 {
        self.tick_ms * i64::from(tick)
    }

    /// What a refresher reads from `grant`.
    fn facts(&self, grant: Grant, mutant: Mutant, refused: Option<u64>) -> GrantFacts {
        let mut expires_at_ms = self.expiry_ms(grant);
        if mutant == Mutant::DueRuleNeverFires {
            expires_at_ms += 100 * self.tick_ms;
        }
        GrantFacts {
            refreshable: grant.refresh,
            expires_at_ms: Some(expires_at_ms),
            lifetime_ms: matches!(self.kind, HarnessKind::Codex | HarnessKind::Kimi)
                .then_some(self.life_ms),
            refusal: Refusal::None,
            access_present: true,
            refresh_fingerprint: Some(refresh_fingerprint(grant)),
            refused_fingerprint: refused,
        }
    }
}

/// Production decisions are pure, so each is computed once per input.
#[derive(Default)]
struct Cache {
    outcome: HashMap<(InstallPolicy, Option<Grant>, Grant), bool>,
    reconcile: HashMap<(Option<Grant>, Option<Grant>), SyncAction>,
    copy_of: HashMap<Grant, Grant>,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum Lock {
    Free,
    Held(u8),
    /// The holder died; a directory lock stays until it is broken.
    Dead,
}

/// A refresher's progress. Daemons 0 and 1 and the person's CLI share it.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum Step {
    Idle,
    /// Decided to refresh; waits for the lock. `seen` is the reading made
    /// before the wait.
    Wanting {
        seen: Grant,
        /// The tick at which it decided.
        at: u8,
        /// A usage query asked, not the scheduled check.
        usage: bool,
    },
    /// Holds the lock (when the refresher takes one) and reads again.
    Locked {
        seen: Grant,
        at: u8,
        usage: bool,
    },
    /// The provider took the request; the reply is in flight. `token` is the
    /// login whose refresh token was spent.
    Exchanging {
        token: Grant,
    },
    /// The reply came; the new login is not stored yet.
    Persisting {
        token: Grant,
        new: Grant,
    },
}

impl Step {
    /// Holds the daemon's handoff admission.
    fn admitted(self) -> bool {
        !matches!(self, Step::Idle)
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
struct Refresher {
    step: Step,
    /// The renewal task will wake again.
    armed: bool,
    draining: bool,
    /// The caller that started this renewal was dropped while the exchange
    /// runs. The exchange itself carries on.
    cancelled: bool,
}

/// The coordinator's pass over the session, in daemon 0.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum Sync {
    Idle,
    /// The worker's snapshot is in flight.
    Asked {
        seen: Option<Grant>,
    },
    Known {
        seen: Option<Grant>,
        copy: Option<Grant>,
    },
    /// An install is in flight.
    Pushing,
    /// The worker's copy is in flight.
    Reading {
        seen: Option<Grant>,
    },
    /// The copy is in hand; adopt it into the profile.
    Pulled {
        incoming: Grant,
        seen: Option<Grant>,
    },
    /// The profile's lock is held and the install is queued for a blocking
    /// thread, which may be delayed arbitrarily.
    Queued {
        incoming: Grant,
        seen: Option<Grant>,
    },
    /// The install runs on its blocking thread and writes and flushes the
    /// replacement beside the file. Slow, and outside the commit lock.
    Staging {
        incoming: Grant,
        seen: Option<Grant>,
    },
    /// Decided to replace the profile's login; the rename is next.
    Adopting {
        incoming: Grant,
    },
    /// The rename is done and the commit lock released; the directory flush
    /// that makes it durable is in progress. A crash before it may lose the
    /// rename, which keeps the old login.
    Syncing,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum Harness {
    Idle,
    Exchanging { token: Grant },
    Persisting { token: Grant, new: Grant },
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash, PartialOrd, Ord)]
enum Spender {
    Daemon(u8),
    Cli,
    Harness,
}

/// Every request that crosses a process boundary.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash, PartialOrd, Ord)]
enum Request {
    /// A refresher's exchange at the provider.
    Exchange(u8),
    /// The harness's exchange at the provider.
    HarnessExchange,
    /// The coordinator asks the worker for its login's snapshot.
    State,
    Install,
    Read,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash, PartialOrd, Ord)]
enum Outcome {
    Done,
    /// The provider refused the refresh token (HTTP 400, 401 or 403).
    Refused,
    /// The provider answered a server error (HTTP 5xx): nothing was spent.
    Failed,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash, PartialOrd, Ord)]
struct Flight {
    request: Request,
    outcome: Outcome,
    /// What the reply carries: the new login, or a copy.
    grant: Option<Grant>,
    /// The stamp of the refresh token the request spent, when it spent one.
    spent: u8,
}

#[derive(Clone, Debug, PartialEq, Eq, Hash)]
struct World {
    // Files and the provider: durable.
    canon: Option<Grant>,
    copy: Option<Grant>,
    latest: [u8; 2],
    revoked: [bool; 2],
    next_stamp: u8,
    now: u8,
    /// The profile's slot lock, by the name each refresher knows it by.
    locks: [Lock; 2],
    // Processes: volatile.
    refreshers: [Refresher; REFRESHERS],
    sync: Sync,
    harness: Harness,
    worker_alive: bool,
    flights: Vec<Flight>,
    // The user-visible state.
    visible: bool,
    signed_family: u8,
    // Ghosts the properties read.
    canon_floor: u8,
    /// Stamps whose successor was never stored.
    lost: u16,
    /// Stamps spent at the provider.
    spent: u16,
    /// Stamps spent by a process outside the lock protocol.
    outsider: u16,
    reuse_unexplained: bool,
    older_replaced: bool,
    stripped_adopted: bool,
    abandoned_after_spend: bool,
    handoff_cancelled: bool,
    // Witnesses.
    fired_daemon_crash: bool,
    fired_worker_crash: bool,
    lost_replies: u16,
    reuse_skipped: bool,
    /// A refresher reused a login that was already due when it was read.
    reused_while_due: bool,
    /// A usage query failed although the login it reread could be used.
    usage_failed_on_valid_login: bool,
    /// A check on daemon 0 has ended since the stored login last changed.
    checked: bool,
    /// A usage query renewed the login.
    usage_renewed: bool,
    /// Per daemon, the refresh tokens it has seen the provider refuse since it
    /// started.
    refused_seen: [u16; REFRESHERS],
    /// Per daemon, the refresh token its renewal owner recorded as refused for
    /// good, until the stored login changes or the daemon restarts. One record
    /// for the login slot, read by the scheduled check and the usage query
    /// alike.
    owner_refused: [Option<Grant>; 2],
    /// A daemon spent a refresh token it had seen the provider refuse.
    retried_refused: bool,
    /// A later decision, scheduled or usage, returned `Refused` for a
    /// recorded refusal: the skip happened, not just the record.
    skipped_refused: bool,
    renewed: bool,
    adopted: bool,
    installed: bool,
    stale_broken: bool,
    commit_timed_out: bool,
}

#[derive(Clone, Debug, PartialEq, Eq, Hash)]
struct Budget {
    crash: u8,
    worker_crash: u8,
    lost: u8,
    spends: u8,
    harness_spends: u8,
    ticks: u8,
    passes: u8,
    logins: u8,
    cli: u8,
    handoffs: u8,
    /// Usage queries that renew the login themselves.
    usage: u8,
    /// Exchanges the provider answers with a server error.
    server_errors: u8,
    /// Callers dropped while their exchange runs.
    cancels: u8,
    /// Times the person signs out: the stored login is confirmed missing.
    logouts: u8,
    /// Checks that cannot read the stored login (an I/O error, an unreadable
    /// Keychain, a document that does not parse).
    unreadable: u8,
}

impl Budget {
    /// The environment faults every scenario allows, and no other action. A
    /// scenario switches on the actions it needs and may raise a fault, but
    /// never lower one: `init_states` refuses a model that does.
    fn faults() -> Self {
        Self {
            crash: 1,
            worker_crash: 1,
            lost: 1,
            spends: 0,
            harness_spends: 0,
            ticks: 0,
            passes: 0,
            logins: 0,
            cli: 0,
            handoffs: 0,
            usage: 0,
            server_errors: 0,
            cancels: 0,
            logouts: 0,
            unreadable: 0,
        }
    }
}

#[derive(Clone, Debug, PartialEq, Eq, Hash)]
struct State {
    world: World,
    budget: Budget,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Action {
    Tick,
    Wake(usize),
    /// A usage query finds the login expired and renews it itself.
    WakeUsage,
    /// The caller of a renewal is dropped while its exchange runs.
    Cancel(usize),
    /// The person signs out: the stored login is confirmed missing.
    Logout,
    /// A check cannot read the stored login.
    CheckUnreadable,
    /// A check finds nothing due and reconciles the record with the login.
    Check,
    /// A scheduled check's decision is `Refused`: it sends nothing.
    SkipRefused,
    /// The provider answers this exchange with a server error.
    DecideTransient(usize),
    /// A deferral reported as a login to redo (mutant only).
    WakeDeferred(usize),
    Acquire(usize),
    Decide(usize),
    Persist(usize),
    /// mj's own deadline abandons an exchange (mutant only).
    ExchangeDeadline(usize),
    /// The harness's commit lock stays held past its bound.
    CommitTimedOut(usize),
    BeginHandoff(usize),
    FinishHandoff(usize),
    SyncBegin,
    SyncDecide,
    SyncPush,
    SyncPull,
    Adopt,
    /// The queued install runs: it reads, compares, and decides.
    AdoptRun,
    /// The replacement is staged: the install takes the commit lock.
    AdoptStage,
    /// The directory flush ends.
    AdoptSync,
    AdoptWrite,
    HarnessWake,
    HarnessPersist,
    Login,
    DaemonCrash(usize),
    WorkerCrash,
    WorkerRecover,
    BreakStale(usize),
    Deliver(Request),
    Lose(Request),
}

/// What a scenario starts with.
#[derive(Clone, Debug)]
struct Init {
    canon: Option<Grant>,
    copy: Option<Grant>,
}

#[derive(Clone)]
struct Login {
    mutant: Mutant,
    env: Env,
    /// The profile is enabled: the quota probe and the grant task serve it.
    enabled: bool,
    /// Daemon 1 shares the home and refreshes too.
    second_daemon: bool,
    commit_lock: CommitLock,
    /// The login the person signs in with holds no refresh token.
    access_only_login: bool,
    init: Vec<Init>,
    budget: Budget,
    cache: Arc<Mutex<Cache>>,
}

const OLD: Grant = Grant {
    family: 0,
    stamp: 1,
    tick: 0,
    refresh: true,
};

impl Login {
    fn scenario(kind: HarnessKind, mutant: Mutant, actions: impl FnOnce(&mut Budget)) -> Self {
        // Every scenario starts with each environment fault once; `actions`
        // adds what the scenario does. `init_states` refuses a model with a
        // fault at zero, so no scenario or test can turn one off.
        let mut budget = Budget::faults();
        actions(&mut budget);
        let mut model = Self {
            mutant,
            env: Env::new(kind, mutant),
            enabled: true,
            second_daemon: false,
            commit_lock: CommitLock::NotTaken,
            access_only_login: false,
            init: Vec::new(),
            budget,
            cache: Arc::new(Mutex::new(Cache::default())),
        };
        // A session started from the host's login and holds its copy.
        model.init = vec![Init {
            canon: Some(OLD),
            copy: Some(model.copy_of(OLD)),
        }];
        model
    }

    /// Two daemons share the home; the first coordinates the session. A
    /// refresh, a lost grant, a reread under the lock, a push and a pull.
    fn refresh(kind: HarnessKind, mutant: Mutant) -> Self {
        let mut model = Self::scenario(kind, mutant, |b| {
            b.spends = 2;
            b.ticks = 2;
            b.passes = 2;
        });
        model.second_daemon = true;
        model
    }

    /// The harness in the session refreshes its copy where the copy holds a
    /// refresh token, beside the daemon's own refresh.
    fn copies(kind: HarnessKind, mutant: Mutant) -> Self {
        Self::scenario(kind, mutant, |b| {
            b.spends = 1;
            b.harness_spends = 1;
            b.ticks = 1;
            b.passes = 2;
        })
    }

    /// The person's own CLI refreshes the same login without the daemon's
    /// help.
    fn outsider(kind: HarnessKind, mutant: Mutant) -> Self {
        Self::scenario(kind, mutant, |b| {
            b.spends = 2;
            b.cli = 1;
            b.ticks = 2;
            b.passes = 2;
        })
    }

    /// One daemon, a login that falls due twice: each renewal arms the next
    /// check.
    fn schedule(kind: HarnessKind, mutant: Mutant) -> Self {
        Self::scenario(kind, mutant, |b| {
            b.spends = 3;
            b.ticks = 2;
        })
    }

    /// A renewal whose result is lost leaves a spent token; the provider refuses
    /// it, and the person then signs in again.
    fn refusal(kind: HarnessKind, mutant: Mutant) -> Self {
        Self::scenario(kind, mutant, |b| {
            b.spends = 3;
            b.ticks = 2;
            b.logins = 1;
            b.passes = 1;
        })
    }

    /// The daemon's scheduled check and a usage query that finds the login
    /// expired renew through one owner, and the provider answers with a
    /// refusal or a server error.
    fn usage(kind: HarnessKind, mutant: Mutant) -> Self {
        Self::scenario(kind, mutant, |b| {
            b.spends = 3;
            b.ticks = 2;
            b.usage = 2;
            b.server_errors = 1;
            b.cancels = 1;
        })
    }

    /// A usage query finds the login expired, and the person signs in with a
    /// login that holds no refresh token.
    fn access_only(kind: HarnessKind, mutant: Mutant) -> Self {
        let mut model = Self::scenario(kind, mutant, |b| {
            b.spends = 2;
            b.ticks = 2;
            b.usage = 1;
            b.logins = 1;
        });
        model.access_only_login = true;
        model
    }

    /// The person signs out after the provider refused the login, and a check
    /// meets a login it cannot read.
    fn signout(kind: HarnessKind, mutant: Mutant) -> Self {
        Self::scenario(kind, mutant, |b| {
            b.spends = 3;
            b.ticks = 2;
            b.logouts = 1;
            b.unreadable = 1;
        })
    }

    /// The person signs in again while a renewal is in flight.
    fn refreshing_login(kind: HarnessKind, mutant: Mutant) -> Self {
        Self::scenario(kind, mutant, |b| {
            b.spends = 1;
            b.ticks = 1;
            b.logins = 1;
        })
    }

    /// A handoff drains the daemon while renewals run.
    fn handoff(kind: HarnessKind, mutant: Mutant) -> Self {
        Self::scenario(kind, mutant, |b| {
            b.spends = 2;
            b.ticks = 1;
            b.handoffs = 1;
        })
    }

    /// A disabled profile whose session still holds a copy.
    fn disabled(kind: HarnessKind, mutant: Mutant) -> Self {
        let mut model = Self::scenario(kind, mutant, |b| {
            b.spends = 2;
            b.ticks = 1;
        });
        model.enabled = false;
        model
    }

    /// The person signs in to another account while a copy of the old one
    /// lives; the harness in the session may refresh it.
    fn switch(kind: HarnessKind, mutant: Mutant) -> Self {
        Self::scenario(kind, mutant, |b| {
            b.harness_spends = 1;
            b.ticks = 1;
            b.passes = 3;
            b.logins = 1;
        })
    }

    /// A session copy that holds a grant newer than the host's, and a copy
    /// beside a host that logged out.
    fn adoption(kind: HarnessKind, mutant: Mutant) -> Self {
        let mut model = Self::scenario(kind, mutant, |b| {
            b.passes = 2;
            b.ticks = 1;
        });
        model.enabled = false;
        let newer = Grant {
            stamp: 2,
            tick: 1,
            ..OLD
        };
        model.init = vec![
            Init {
                canon: Some(OLD),
                copy: Some(newer),
            },
            Init {
                canon: None,
                copy: Some(model.copy_of(newer)),
            },
        ];
        model
    }

    // ----- production decisions, by the abstract grant ----------------------

    fn snapshot(&self, grant: Option<Grant>) -> (CredentialSnapshot, Vec<u8>) {
        match grant {
            Some(grant) => {
                let bytes = self.env.bytes(grant);
                (CredentialSnapshot::of(self.env.kind, &bytes), bytes)
            }
            None => (CredentialSnapshot::absent(), Vec::new()),
        }
    }

    /// The copy a session is handed from the host's login: through the same
    /// function the staging and the push call.
    fn copy_of(&self, grant: Grant) -> Grant {
        if self.mutant == Mutant::CopiesKeepRefreshToken {
            return grant;
        }
        if let Some(copy) = self.cache.lock().unwrap().copy_of.get(&grant) {
            return *copy;
        }
        let bytes = self.env.bytes(grant);
        let copy = credential_copy_for_harness(self.env.kind, &bytes);
        let copy = Grant {
            refresh: grant.refresh && copy.as_ref() == bytes.as_slice(),
            ..grant
        };
        self.cache.lock().unwrap().copy_of.insert(grant, copy);
        copy
    }

    fn replaces(&self, policy: InstallPolicy, current: Option<Grant>, incoming: Grant) -> bool {
        let key = (policy, current, incoming);
        if let Some(replaces) = self.cache.lock().unwrap().outcome.get(&key) {
            return *replaces;
        }
        let (snapshot, current_bytes) = self.snapshot(current);
        let incoming_bytes = self.env.bytes(incoming);
        let incoming_snapshot = CredentialSnapshot::of(self.env.kind, &incoming_bytes);
        let replaces = install_outcome(
            policy,
            self.env.kind,
            (&snapshot, &current_bytes),
            (&incoming_snapshot, &incoming_bytes),
        ) == InstallOutcome::Replace;
        self.cache.lock().unwrap().outcome.insert(key, replaces);
        replaces
    }

    fn sync_action(&self, canon: Option<Grant>, copy: Option<Grant>) -> SyncAction {
        if let Some(action) = self.cache.lock().unwrap().reconcile.get(&(canon, copy)) {
            return *action;
        }
        let action = reconcile_copies(&self.snapshot(canon).0, &self.snapshot(copy).0);
        self.cache
            .lock()
            .unwrap()
            .reconcile
            .insert((canon, copy), action);
        action
    }

    /// Whether the profile's installer replaces `current` with `incoming`.
    fn adopt_replaces(&self, current: Option<Grant>, incoming: Grant) -> bool {
        match self.mutant {
            Mutant::AdoptsOlderCopy => true,
            Mutant::CanonicalNeverAdoptsCopies => false,
            Mutant::CanonicalAdoptsStrippedCopy => {
                self.replaces(InstallPolicy::SessionCopy, current, incoming)
            }
            _ => self.replaces(InstallPolicy::Canonical, current, incoming),
        }
    }

    /// Which refreshers the daemon has for this profile.
    fn renewer(&self, live_copy: bool) -> bool {
        let live = live_copy && self.mutant != Mutant::NoRenewerForLiveCopies;
        if self.env.kind.copies_omit_refresh_token() {
            needs_grant_task(self.env.kind, self.enabled, live)
        } else {
            self.enabled
        }
    }

    fn decision(
        &self,
        first: Grant,
        admission: Admission,
        reread: Option<Grant>,
        now: u8,
        usage: bool,
        refused: Option<Grant>,
    ) -> RefreshDecision {
        // A usage query renews no earlier than it must.
        let rule = if usage {
            RefreshRule::AT_EXPIRY
        } else {
            self.env.rule.expect("a harness the daemon refreshes")
        };
        let refused = refused.map(refresh_fingerprint);
        let first = self.env.facts(first, self.mutant, refused);
        let reread = reread.map(|grant| self.env.facts(grant, self.mutant, refused));
        let decision = refresh_decision(
            rule,
            &first,
            self.env.now_ms(now),
            admission,
            reread.as_ref(),
        );
        // The first read is not asked: a usage query rejects a valid login it
        // finds already replaced, refreshable or not.
        if self.mutant == Mutant::FirstReadRejectsReplacement
            && usage
            && reread.is_none()
            && decision == RefreshDecision::Reuse
        {
            return RefreshDecision::Wait { due_at_ms: None };
        }
        // The old behaviour: a replacement without a refresh token is nothing
        // to use, even when its access token is good.
        if self.mutant == Mutant::RejectsAccessOnlyReplacement
            && decision == RefreshDecision::Reuse
            && reread.is_some_and(|facts| !facts.refreshable)
        {
            return RefreshDecision::Wait { due_at_ms: None };
        }
        decision
    }

    /// Whether `grant` is due, the way the harness itself decides.
    fn harness_due(&self, w: &World, grant: Grant) -> bool {
        let rule = self.env.rule.unwrap_or(RefreshRule::AT_EXPIRY);
        let facts = self.env.facts(grant, Mutant::None, None);
        refresh_due_at(rule, &facts).is_some_and(|due_at| due_at <= self.env.now_ms(w.now))
    }

    fn live_copy(w: &World) -> bool {
        w.copy.is_some()
    }

    /// Whether the harness's own commit lock is held by this daemon's pass:
    /// across one read-compare-write, or (the mutant) from the pass's first
    /// request to its last.
    /// The same model with the design not taken: Mjolnir takes the harness's
    /// commit lock around its install.
    fn with_commit_lock(mut self, lock: CommitLock) -> Self {
        self.commit_lock = lock;
        self
    }

    fn commit_held(&self, w: &World) -> bool {
        match self.commit_lock {
            CommitLock::NotTaken => false,
            CommitLock::Local => match self.mutant {
                Mutant::CommitLockAcrossIo => !matches!(w.sync, Sync::Idle),
                Mutant::CommitLockBeforeQueue => matches!(
                    w.sync,
                    Sync::Queued { .. } | Sync::Staging { .. } | Sync::Adopting { .. }
                ),
                Mutant::FlushInsideCommitLock => matches!(
                    w.sync,
                    Sync::Staging { .. } | Sync::Adopting { .. } | Sync::Syncing
                ),
                _ => matches!(w.sync, Sync::Adopting { .. }),
            },
        }
    }

    /// The pass waits on something that can take arbitrarily long: another
    /// process, a queue for a blocking thread, or the disk.
    fn waits_on_others(sync: Sync) -> bool {
        matches!(
            sync,
            Sync::Asked { .. }
                | Sync::Pushing
                | Sync::Reading { .. }
                | Sync::Queued { .. }
                | Sync::Staging { .. }
                | Sync::Syncing
        )
    }

    /// Nothing the processes themselves can do is left: the run has settled
    /// whatever the environment may still do (another crash, a login, a lost
    /// reply). A protocol that settles only because a later crash restarts its
    /// tasks has not settled.
    fn quiescent(&self, s: &State) -> bool {
        let mut actions = Vec::new();
        self.actions(s, &mut actions);
        let time_over = s.budget.ticks == 0 || s.world.now == MAX_NOW;
        time_over
            && actions.into_iter().all(|action| {
                matches!(
                    action,
                    Action::Tick
                        | Action::DaemonCrash(_)
                        | Action::WorkerCrash
                        | Action::Lose(_)
                        | Action::Login
                        | Action::WakeUsage
                        | Action::Cancel(_)
                        | Action::Logout
                        | Action::SkipRefused
                        | Action::CheckUnreadable
                        | Action::BeginHandoff(_)
                )
            })
    }

    /// The session holds what the host would hand it: a pass has nothing to do.
    fn converged(&self, w: &World) -> bool {
        w.copy == w.canon.map(|canon| self.copy_of(canon))
    }

    fn cli_takes_lock(&self) -> bool {
        matches!(self.env.native, NativeLocking::SameLocks)
    }

    fn commit_only(&self) -> bool {
        matches!(self.env.native, NativeLocking::CommitOnly { .. })
    }

    /// The refresher takes the profile's lock.
    fn takes_lock(&self, r: usize) -> bool {
        r != CLI || self.cli_takes_lock()
    }

    fn lock_index(&self, r: usize) -> usize {
        self.env.lock_of[r]
    }

    fn daemon_exists(&self, r: usize) -> bool {
        r == 0 || (r == 1 && self.second_daemon)
    }

    /// Whether the slot's record should hold a refusal: the provider refused
    /// the refresh token the stored login holds (a ghost of the daemon's
    /// history, not its record), and nothing else.
    fn expected_record(&self, w: &World) -> bool {
        self.records_refusals()
            && w.canon
                .is_some_and(|canon| w.refused_seen[0] & bit(canon.stamp) != 0)
    }

    /// A check reads the stored login and reconciles the owner's record with
    /// it: the record holds only while the stored login's refresh token is the
    /// refused one, and ends when the login changed or is confirmed missing.
    fn reconcile_record(&self, w: &mut World) {
        let Some(refused) = w.owner_refused[0] else {
            return;
        };
        let stale = match w.canon {
            None => self.mutant != Mutant::VanishedLoginKeepsRecord,
            Some(canon) => refresh_fingerprint(canon) != refresh_fingerprint(refused),
        };
        if stale {
            w.owner_refused[0] = None;
        }
    }

    /// A check on daemon `r` ended: whatever it found, it reconciled the
    /// record with the stored login first.
    fn check_ended(&self, w: &mut World, r: usize) {
        if r == 0 {
            self.reconcile_record(w);
            w.checked = true;
        }
    }

    /// Only Claude's production path records a refused refresh token (#1832):
    /// the daemon's Codex, Kimi and Muse renewals pass no refused fingerprint,
    /// so they send a refused token again, here as in production.
    fn records_refusals(&self) -> bool {
        self.env.kind == HarnessKind::Claude
    }

    /// Whether `refresher` may start a refresh now.
    fn wants_refresh(&self, s: &State, r: usize) -> Option<(Grant, RefreshDecision)> {
        let w = &s.world;
        let rs = &w.refreshers[r];
        if rs.step != Step::Idle || s.budget.spends == 0 {
            return None;
        }
        let first = w.canon?;
        if r == CLI {
            if s.budget.cli == 0 {
                return None;
            }
        } else {
            // A refusal does not stop the renewal task, which rechecks after
            // its interval whatever the last check found.
            if !self.daemon_exists(r) || !rs.armed {
                return None;
            }
            if !self.renewer(r == 0 && Self::live_copy(w)) {
                return None;
            }
        }
        let admission = if rs.draining {
            Admission::Draining
        } else {
            Admission::Open
        };
        Some((
            first,
            self.decision(
                first,
                admission,
                None,
                w.now,
                false,
                self.refused_for(w, r, false),
            ),
        ))
    }

    /// The refresh token the renewal owner of daemon `r`'s slot recorded as
    /// refused, as the path asking sees it. Both paths read the one record; the
    /// mutants make one path or all paths forget it.
    fn refused_for(&self, w: &World, r: usize, usage: bool) -> Option<Grant> {
        if r >= 2
            || self.mutant == Mutant::RetriesRefusedToken
            || (usage && self.mutant == Mutant::UsagePathBypassesOwner)
        {
            return None;
        }
        w.owner_refused[r]
    }

    /// What a usage query on daemon 0 does with the login it reads: use it,
    /// renew it, or find nothing it can use.
    fn usage_read(&self, s: &State) -> Option<(Grant, RefreshDecision)> {
        let w = &s.world;
        let rs = &w.refreshers[0];
        if rs.step != Step::Idle || s.budget.usage == 0 {
            return None;
        }
        let first = w.canon?;
        let admission = if rs.draining {
            Admission::Draining
        } else {
            Admission::Open
        };
        let decision = self.decision(
            first,
            admission,
            None,
            w.now,
            true,
            self.refused_for(w, 0, true),
        );
        Some((first, decision))
    }

    fn send(w: &mut World, flight: Flight) {
        w.flights.push(flight);
        w.flights.sort();
    }

    /// The provider takes a spend of `token`'s refresh token.
    fn provider_spend(&self, w: &mut World, token: Grant, spender: Spender) -> Flight {
        let family = usize::from(token.family);
        let request = match spender {
            Spender::Harness => Request::HarnessExchange,
            Spender::Daemon(r) => Request::Exchange(r),
            Spender::Cli => Request::Exchange(CLI as u8),
        };
        let refused = Flight {
            request,
            outcome: Outcome::Refused,
            grant: None,
            spent: token.stamp,
        };
        let reused = self.env.rotates && w.latest[family] != token.stamp;
        w.spent |= bit(token.stamp);
        // A process outside the lock protocol (the person's CLI, where the
        // harness does not take Mjolnir's lock) may spend a token another
        // refresher spends under it.
        if spender == Spender::Cli && !matches!(self.env.native, NativeLocking::SameLocks) {
            w.outsider |= bit(token.stamp);
        }
        if self.env.rotates && w.revoked[family] {
            return refused;
        }
        if reused {
            w.revoked[family] = true;
            // A token may be spent twice when its first spend's result never
            // reached a file, or when a process outside the lock spent it.
            if (w.lost | w.outsider) & bit(token.stamp) == 0 {
                w.reuse_unexplained = true;
            }
            return refused;
        }
        let new = Grant {
            family: token.family,
            stamp: w.next_stamp,
            tick: w.now,
            refresh: true,
        };
        w.next_stamp += 1;
        w.latest[family] = new.stamp;
        Flight {
            request,
            outcome: Outcome::Done,
            grant: Some(new),
            spent: token.stamp,
        }
    }

    /// A flight's reply never reaches its caller: the grant it carried is
    /// nowhere.
    fn drop_flight(w: &mut World, flight: Flight) {
        if flight.outcome == Outcome::Done && flight.spent != 0 {
            w.lost |= bit(flight.spent);
        }
    }

    fn release(&self, w: &mut World, r: usize) {
        if self.takes_lock(r) {
            let index = self.lock_index(r);
            if w.locks[index] == Lock::Held(r as u8) {
                w.locks[index] = Lock::Free;
            }
        }
    }

    /// Store a login the file's owner wrote, and note what the write replaced.
    fn write_canon(&self, w: &mut World, new: Grant, install: bool) {
        if install && w.canon.is_some_and(|current| current.stamp > new.stamp) {
            w.older_replaced = true;
        }
        if install && !new.refresh {
            w.stripped_adopted = true;
        }
        w.canon = Some(new);
        w.checked = false;
        // A new login is not the one that was refused.
        w.visible = false;
    }

    /// A daemon's volatile state is gone: a crash, or a handoff's end.
    fn reset_daemon(&self, w: &mut World, d: usize, crashed: bool) {
        let rs = w.refreshers[d];
        match rs.step {
            Step::Persisting { token, .. } => w.lost |= bit(token.stamp),
            Step::Exchanging { .. } => {
                // The request took effect; the reply goes nowhere.
                let at = w
                    .flights
                    .iter()
                    .position(|flight| flight.request == Request::Exchange(d as u8));
                if let Some(at) = at {
                    let flight = w.flights.remove(at);
                    Self::drop_flight(w, flight);
                }
            }
            _ => {}
        }
        if !crashed
            && rs.step.admitted()
            && matches!(rs.step, Step::Exchanging { .. } | Step::Persisting { .. })
        {
            w.handoff_cancelled = true;
        }
        let index = self.lock_index(d);
        if self.takes_lock(d) && w.locks[index] == Lock::Held(d as u8) {
            w.locks[index] = if self.env.stale_on_crash {
                Lock::Dead
            } else {
                Lock::Free
            };
        }
        w.refreshers[d] = Refresher {
            step: Step::Idle,
            armed: true,
            draining: false,
            cancelled: false,
        };
        // What the task learned about refused tokens is in its memory only.
        w.refused_seen[d] = 0;
        w.owner_refused[d] = None;
        if d == 0 {
            w.checked = false;
            // The coordinator's pass dies with the daemon, and so do the
            // replies it was waiting for.
            w.flights.retain(|flight| {
                !matches!(
                    flight.request,
                    Request::State | Request::Install | Request::Read
                )
            });
            // An adopt's hold of the profile's lock was released with the
            // refresher's above: one lock, one holder.
            w.sync = Sync::Idle;
        }
    }
}

impl Model for Login {
    type State = State;
    type Action = Action;

    fn init_states(&self) -> Vec<State> {
        assert!(
            self.budget.crash > 0 && self.budget.worker_crash > 0 && self.budget.lost > 0,
            "a scenario may not disable a fault: daemon crash, worker crash or lost reply"
        );
        self.init
            .iter()
            .map(|init| {
                let mut latest = [0; 2];
                let mut next_stamp = 1;
                for grant in init.canon.iter().chain(&init.copy) {
                    latest[usize::from(grant.family)] =
                        latest[usize::from(grant.family)].max(grant.stamp);
                    next_stamp = next_stamp.max(grant.stamp + 1);
                }
                let refresher = Refresher {
                    step: Step::Idle,
                    armed: true,
                    draining: false,
                    cancelled: false,
                };
                State {
                    world: World {
                        canon: init.canon,
                        copy: init.copy,
                        latest,
                        revoked: [false; 2],
                        next_stamp,
                        now: 0,
                        locks: [Lock::Free; 2],
                        refreshers: [refresher; REFRESHERS],
                        sync: Sync::Idle,
                        harness: Harness::Idle,
                        worker_alive: true,
                        flights: Vec::new(),
                        visible: false,
                        signed_family: 0,
                        canon_floor: init.canon.map_or(0, |grant| grant.stamp),
                        lost: 0,
                        spent: 0,
                        outsider: 0,
                        reuse_unexplained: false,
                        older_replaced: false,
                        stripped_adopted: false,
                        abandoned_after_spend: false,
                        handoff_cancelled: false,
                        fired_daemon_crash: false,
                        fired_worker_crash: false,
                        lost_replies: 0,
                        reuse_skipped: false,
                        reused_while_due: false,
                        usage_failed_on_valid_login: false,
                        checked: false,
                        usage_renewed: false,
                        refused_seen: [0; REFRESHERS],
                        owner_refused: [None; 2],
                        retried_refused: false,
                        skipped_refused: false,
                        renewed: false,
                        adopted: false,
                        installed: false,
                        stale_broken: false,
                        commit_timed_out: false,
                    },
                    budget: self.budget.clone(),
                }
            })
            .collect()
    }

    #[allow(clippy::too_many_lines)]
    fn actions(&self, s: &State, out: &mut Vec<Action>) {
        let w = &s.world;
        let b = &s.budget;
        if b.ticks > 0 && w.now < MAX_NOW {
            out.push(Action::Tick);
        }
        for r in 0..REFRESHERS {
            if r != CLI && !self.daemon_exists(r) {
                continue;
            }
            let rs = &w.refreshers[r];
            match rs.step {
                Step::Idle => match self.wants_refresh(s, r) {
                    Some((_, RefreshDecision::Lock)) => out.push(Action::Wake(r)),
                    // The check sits out a due login whose token it holds
                    // refused; once seen, the witness stays set.
                    Some((_, RefreshDecision::Refused)) if !w.skipped_refused => {
                        out.push(Action::SkipRefused);
                    }
                    Some((_, RefreshDecision::Defer(_)))
                        if self.mutant == Mutant::DeferralReportedAsSignIn =>
                    {
                        out.push(Action::WakeDeferred(r));
                    }
                    _ => {}
                },
                Step::Wanting { .. } => {
                    let lock_free =
                        !self.takes_lock(r) || w.locks[self.lock_index(r)] == Lock::Free;
                    if lock_free {
                        out.push(Action::Acquire(r));
                    }
                }
                Step::Locked { .. } => {
                    out.push(Action::Decide(r));
                    if b.server_errors > 0 && r != CLI {
                        out.push(Action::DecideTransient(r));
                    }
                }
                Step::Exchanging { .. } => {
                    if b.cancels > 0 && r < 2 && !rs.cancelled {
                        out.push(Action::Cancel(r));
                    }
                    if self.mutant == Mutant::ExchangeDeadline
                        && w.flights
                            .iter()
                            .any(|f| f.request == Request::Exchange(r as u8))
                    {
                        out.push(Action::ExchangeDeadline(r));
                    }
                }
                Step::Persisting { .. } => {
                    let commit_blocked = self.commit_only() && self.commit_held(w);
                    if commit_blocked {
                        // The commit lock is held by an adopt that waits on
                        // another process or a queue; past its bound the
                        // commit fails.
                        if Self::waits_on_others(w.sync) {
                            out.push(Action::CommitTimedOut(r));
                        }
                    } else {
                        out.push(Action::Persist(r));
                    }
                }
            }
            if r == 0
                && rs.step == Step::Idle
                && w.owner_refused[0].is_some() != self.expected_record(w)
                && w.canon.is_none_or(|canon| {
                    self.decision(
                        canon,
                        Admission::Open,
                        None,
                        w.now,
                        false,
                        self.refused_for(w, 0, false),
                    ) != RefreshDecision::Lock
                })
            {
                out.push(Action::Check);
            }
            if r == 0 && rs.step == Step::Idle && b.unreadable > 0 {
                out.push(Action::CheckUnreadable);
            }
            if r == 0 && b.logouts > 0 && w.canon.is_some() {
                out.push(Action::Logout);
            }
            if r == 0 && self.usage_read(s).is_some() {
                out.push(Action::WakeUsage);
            }
            if r != CLI && b.handoffs > 0 && !rs.draining {
                out.push(Action::BeginHandoff(r));
            }
            if r != CLI
                && rs.draining
                && (!rs.step.admitted() || self.mutant == Mutant::RenewalIgnoresAdmission)
            {
                out.push(Action::FinishHandoff(r));
            }
        }
        // The coordinator.
        match w.sync {
            Sync::Idle => {
                if b.passes > 0 && w.worker_alive && !self.converged(w) {
                    out.push(Action::SyncBegin);
                }
            }
            Sync::Known { seen, copy } => match self.sync_action(seen, copy) {
                SyncAction::None => out.push(Action::SyncDecide),
                SyncAction::Push => {
                    if w.worker_alive {
                        out.push(Action::SyncPush);
                    }
                }
                SyncAction::Pull => {
                    if w.worker_alive {
                        out.push(Action::SyncPull);
                    }
                }
            },
            Sync::Pulled { .. } => {
                let lock = w.locks[self.lock_index(0)];
                if lock == Lock::Free {
                    out.push(Action::Adopt);
                }
            }
            Sync::Queued { .. } => out.push(Action::AdoptStage),
            Sync::Staging { .. } => out.push(Action::AdoptRun),
            Sync::Syncing => out.push(Action::AdoptSync),
            Sync::Adopting { .. } => out.push(Action::AdoptWrite),
            Sync::Asked { .. } | Sync::Pushing | Sync::Reading { .. } => {}
        }
        // The harness in the session.
        match w.harness {
            Harness::Idle => {
                if w.worker_alive
                    && b.harness_spends > 0
                    && w.copy
                        .is_some_and(|copy| copy.refresh && self.harness_due(w, copy))
                {
                    out.push(Action::HarnessWake);
                }
            }
            Harness::Persisting { .. } => out.push(Action::HarnessPersist),
            Harness::Exchanging { .. } => {}
        }
        if b.logins > 0 && !(self.commit_only() && self.commit_held(w)) {
            out.push(Action::Login);
        }
        // Environment.
        if b.crash > 0 {
            for d in 0..2 {
                if self.daemon_exists(d) {
                    out.push(Action::DaemonCrash(d));
                }
            }
        }
        if b.worker_crash > 0 && w.worker_alive {
            out.push(Action::WorkerCrash);
        }
        if !w.worker_alive {
            out.push(Action::WorkerRecover);
        }
        for (index, lock) in w.locks.iter().enumerate() {
            if *lock == Lock::Dead {
                out.push(Action::BreakStale(index));
            }
        }
        for flight in &w.flights {
            out.push(Action::Deliver(flight.request));
            if b.lost > 0 {
                out.push(Action::Lose(flight.request));
            }
        }
    }

    #[allow(clippy::too_many_lines)]
    fn next_state(&self, last: &State, action: Action) -> Option<State> {
        let mut n = last.clone();
        let w = &mut n.world;
        let b = &mut n.budget;
        match action {
            Action::Tick => {
                b.ticks -= 1;
                w.now += 1;
            }
            Action::Wake(r) => {
                let (first, _) = self.wants_refresh(last, r)?;
                if r == CLI {
                    b.cli -= 1;
                }
                w.refreshers[r].cancelled = false;
                w.refreshers[r].step = Step::Wanting {
                    seen: first,
                    at: w.now,
                    usage: false,
                };
            }
            Action::Check => {
                self.check_ended(w, 0);
            }
            Action::SkipRefused => {
                w.skipped_refused = true;
            }
            Action::Logout => {
                b.logouts -= 1;
                w.canon = None;
                w.visible = false;
                w.checked = false;
            }
            Action::CheckUnreadable => {
                // The login was not read, so nothing is reconciled and the
                // record stands. It is not a check of the stored login.
                b.unreadable -= 1;
                if self.mutant == Mutant::UnreadableLoginClearsRecord {
                    w.owner_refused[0] = None;
                }
            }
            Action::Cancel(r) => {
                if !matches!(w.refreshers[r].step, Step::Exchanging { .. }) {
                    return None;
                }
                b.cancels -= 1;
                w.refreshers[r].cancelled = true;
            }
            Action::WakeUsage => {
                let (first, decision) = self.usage_read(last)?;
                b.usage -= 1;
                match decision {
                    RefreshDecision::Lock => {
                        w.refreshers[0].cancelled = false;
                        w.refreshers[0].step = Step::Wanting {
                            seen: first,
                            at: w.now,
                            usage: true,
                        };
                    }
                    // The login read cannot serve the request, though its
                    // access token is good.
                    RefreshDecision::Wait { .. }
                        if self.env.expiry_ms(first) > self.env.now_ms(w.now) =>
                    {
                        w.usage_failed_on_valid_login = true;
                    }
                    RefreshDecision::Refused => w.skipped_refused = true,
                    _ => {}
                }
            }
            Action::WakeDeferred(r) => {
                let _ = self.wants_refresh(last, r)?;
                w.visible = true;
            }
            Action::Acquire(r) => {
                let Step::Wanting { seen, at, usage } = w.refreshers[r].step else {
                    return None;
                };
                if self.takes_lock(r) {
                    let index = self.lock_index(r);
                    if w.locks[index] != Lock::Free {
                        return None;
                    }
                    w.locks[index] = Lock::Held(r as u8);
                }
                w.refreshers[r].step = Step::Locked { seen, at, usage };
            }
            Action::Decide(r) => {
                let Step::Locked { seen, at, usage } = w.refreshers[r].step else {
                    return None;
                };
                let reread = if self.mutant == Mutant::NoRereadUnderLock {
                    Some(seen)
                } else {
                    w.canon
                };
                // The reread login is judged when it was read.
                let now = if self.mutant == Mutant::StaleClock {
                    at
                } else {
                    w.now
                };
                let decision = match reread {
                    Some(reread) => self.decision(
                        seen,
                        Admission::Open,
                        Some(reread),
                        now,
                        usage,
                        self.refused_for(w, r, usage),
                    ),
                    None => RefreshDecision::Wait { due_at_ms: None },
                };
                match decision {
                    RefreshDecision::Exchange => {
                        let token = reread?;
                        if usage {
                            w.usage_renewed = true;
                        }
                        if w.refused_seen[r] & bit(token.stamp) != 0 {
                            w.retried_refused = true;
                        }
                        // Refreshers that decided together may overshoot the
                        // budget by the ones already waiting.
                        b.spends = b.spends.saturating_sub(1);
                        let spender = if r == CLI {
                            Spender::Cli
                        } else {
                            Spender::Daemon(r as u8)
                        };
                        let flight = self.provider_spend(w, token, spender);
                        Self::send(w, flight);
                        w.refreshers[r].step = Step::Exchanging { token };
                    }
                    _ => {
                        if usage
                            && matches!(decision, RefreshDecision::Wait { .. })
                            && reread.is_some_and(|grant| {
                                self.env.expiry_ms(grant) > self.env.now_ms(w.now)
                            })
                        {
                            w.usage_failed_on_valid_login = true;
                        }
                        if decision == RefreshDecision::Refused {
                            w.skipped_refused = true;
                        }
                        if decision == RefreshDecision::Reuse {
                            w.reuse_skipped = true;
                            if reread.is_some_and(|grant| self.harness_due(w, grant)) {
                                w.reused_while_due = true;
                            }
                        }
                        self.release(w, r);
                        w.refreshers[r].step = Step::Idle;
                        self.check_ended(w, r);
                    }
                }
            }
            Action::DecideTransient(r) => {
                // The same decision as `Decide`; when it says exchange, the
                // provider answers a server error and nothing is spent.
                let Step::Locked { seen, usage, .. } = w.refreshers[r].step else {
                    return None;
                };
                let reread = w.canon?;
                let decision = self.decision(
                    seen,
                    Admission::Open,
                    Some(reread),
                    w.now,
                    usage,
                    self.refused_for(w, r, usage),
                );
                if decision != RefreshDecision::Exchange {
                    return None;
                }
                b.server_errors -= 1;
                b.spends = b.spends.saturating_sub(1);
                Self::send(
                    w,
                    Flight {
                        request: Request::Exchange(r as u8),
                        outcome: Outcome::Failed,
                        grant: None,
                        spent: 0,
                    },
                );
                w.refreshers[r].step = Step::Exchanging { token: reread };
            }
            Action::Persist(r) => {
                let Step::Persisting { token, new } = w.refreshers[r].step else {
                    return None;
                };
                // Codex commits compare the stored login with the one the
                // exchange started from; the other harnesses write.
                let compare = self.commit_only();
                if compare && w.canon != Some(token) {
                    w.lost |= bit(token.stamp);
                } else {
                    self.write_canon(w, new, false);
                    w.renewed = true;
                }
                self.release(w, r);
                w.refreshers[r].step = Step::Idle;
                self.check_ended(w, r);
                if r != CLI {
                    // The renewal task sleeps until the new login is due, and
                    // never more than one tick.
                    let due_at_ms = self.env.rule.and_then(|rule| {
                        refresh_due_at(rule, &self.env.facts(new, Mutant::None, None))
                    });
                    let state = due_at_ms.map_or(RenewalState::Unscheduled, |at_ms| {
                        RenewalState::Due { at_ms }
                    });
                    let wake = renewal_wake(
                        state,
                        self.env.now_ms(w.now),
                        std::time::Duration::from_millis(self.env.tick_ms.unsigned_abs()),
                        std::time::Duration::from_secs(1),
                    );
                    w.refreshers[r].armed = if self.mutant == Mutant::RenewalDropsSchedule {
                        false
                    } else {
                        wake.is_some()
                    };
                }
            }
            Action::ExchangeDeadline(r) => {
                // The daemon gives up on a request the provider has answered.
                let at = w
                    .flights
                    .iter()
                    .position(|f| f.request == Request::Exchange(r as u8))?;
                let flight = w.flights.remove(at);
                if flight.outcome == Outcome::Done {
                    w.abandoned_after_spend = true;
                }
                Self::drop_flight(w, flight);
                self.release(w, r);
                w.refreshers[r].step = Step::Idle;
            }
            Action::CommitTimedOut(r) => {
                let Step::Persisting { token, .. } = w.refreshers[r].step else {
                    return None;
                };
                // The new login is dropped; the profile holds the spent one.
                w.lost |= bit(token.stamp);
                w.commit_timed_out = true;
                self.release(w, r);
                w.refreshers[r].step = Step::Idle;
            }
            Action::BeginHandoff(d) => {
                b.handoffs -= 1;
                w.refreshers[d].draining = true;
            }
            Action::FinishHandoff(d) => {
                self.reset_daemon(w, d, false);
            }
            Action::SyncBegin => {
                b.passes -= 1;
                // The pass reads the profile's login, then asks the worker.
                let seen = w.canon;
                let copy = w.copy;
                Self::send(
                    w,
                    Flight {
                        request: Request::State,
                        outcome: Outcome::Done,
                        grant: copy,
                        spent: 0,
                    },
                );
                w.sync = Sync::Asked { seen };
            }
            Action::SyncDecide => {
                let Sync::Known { .. } = w.sync else {
                    return None;
                };
                w.sync = Sync::Idle;
            }
            Action::SyncPush => {
                let Sync::Known { seen, .. } = w.sync else {
                    return None;
                };
                let incoming = self.copy_of(seen?);
                // The worker reads its copy again under its lock.
                let reread = if self.mutant == Mutant::InstallWithoutReread {
                    match w.sync {
                        Sync::Known { copy, .. } => copy,
                        _ => None,
                    }
                } else {
                    w.copy
                };
                if self.replaces(InstallPolicy::SessionCopy, reread, incoming) {
                    if w.copy.is_some_and(|copy| copy.stamp > incoming.stamp) {
                        w.older_replaced = true;
                    }
                    w.copy = Some(incoming);
                    w.installed = true;
                }
                Self::send(
                    w,
                    Flight {
                        request: Request::Install,
                        outcome: Outcome::Done,
                        grant: w.copy,
                        spent: 0,
                    },
                );
                w.sync = Sync::Pushing;
            }
            Action::SyncPull => {
                let Sync::Known { seen, .. } = w.sync else {
                    return None;
                };
                Self::send(
                    w,
                    Flight {
                        request: Request::Read,
                        outcome: Outcome::Done,
                        grant: w.copy,
                        spent: 0,
                    },
                );
                w.sync = Sync::Reading { seen };
            }
            Action::Adopt => {
                let Sync::Pulled { incoming, seen } = w.sync else {
                    return None;
                };
                let index = self.lock_index(0);
                if w.locks[index] != Lock::Free {
                    return None;
                }
                w.locks[index] = Lock::Held(0);
                w.sync = Sync::Queued { incoming, seen };
            }
            Action::AdoptStage => {
                let Sync::Queued { incoming, seen } = w.sync else {
                    return None;
                };
                w.sync = Sync::Staging { incoming, seen };
            }
            Action::AdoptRun => {
                let Sync::Staging { incoming, seen } = w.sync else {
                    return None;
                };
                let current = if self.mutant == Mutant::InstallWithoutReread {
                    seen
                } else {
                    w.canon
                };
                if self.adopt_replaces(current, incoming) {
                    w.sync = Sync::Adopting { incoming };
                } else {
                    let index = self.lock_index(0);
                    w.locks[index] = Lock::Free;
                    w.sync = Sync::Idle;
                }
            }
            Action::AdoptWrite => {
                let Sync::Adopting { incoming } = w.sync else {
                    return None;
                };
                self.write_canon(w, incoming, true);
                w.adopted = true;
                w.sync = Sync::Syncing;
            }
            Action::AdoptSync => {
                let Sync::Syncing = w.sync else {
                    return None;
                };
                let index = self.lock_index(0);
                if w.locks[index] == Lock::Held(0) {
                    w.locks[index] = Lock::Free;
                }
                w.sync = Sync::Idle;
            }
            Action::HarnessWake => {
                let token = w.copy?;
                b.harness_spends -= 1;
                let flight = self.provider_spend(w, token, Spender::Harness);
                Self::send(w, flight);
                w.harness = Harness::Exchanging { token };
            }
            Action::HarnessPersist => {
                let Harness::Persisting { new, .. } = w.harness else {
                    return None;
                };
                w.copy = Some(new);
                w.harness = Harness::Idle;
            }
            Action::Login => {
                b.logins -= 1;
                let grant = Grant {
                    family: 1,
                    stamp: w.next_stamp,
                    tick: w.now,
                    refresh: !self.access_only_login,
                };
                w.next_stamp += 1;
                w.latest[1] = grant.stamp;
                w.revoked[1] = false;
                w.canon = Some(grant);
                w.canon_floor = grant.stamp;
                w.checked = false;
                w.signed_family = 1;
                if self.mutant != Mutant::NoticeSurvivesLogin {
                    w.visible = false;
                }
            }
            Action::DaemonCrash(d) => {
                b.crash -= 1;
                w.fired_daemon_crash = true;
                self.reset_daemon(w, d, true);
            }
            Action::WorkerCrash => {
                b.worker_crash -= 1;
                w.fired_worker_crash = true;
                w.worker_alive = false;
                if let Harness::Persisting { token, .. } = w.harness {
                    w.lost |= bit(token.stamp);
                }
                w.harness = Harness::Idle;
                // Replies from the worker, and its exchange, are cut.
                for flight in std::mem::take(&mut w.flights) {
                    if matches!(
                        flight.request,
                        Request::State
                            | Request::Install
                            | Request::Read
                            | Request::HarnessExchange
                    ) {
                        Self::drop_flight(w, flight);
                        continue;
                    }
                    w.flights.push(flight);
                }
                // The coordinator hears the connection fail.
                if matches!(
                    w.sync,
                    Sync::Asked { .. } | Sync::Pushing | Sync::Reading { .. } | Sync::Known { .. }
                ) {
                    w.sync = Sync::Idle;
                }
            }
            Action::WorkerRecover => {
                w.worker_alive = true;
            }
            Action::BreakStale(index) => {
                w.locks[index] = Lock::Free;
                w.stale_broken = true;
            }
            Action::Deliver(request) => {
                let at = w.flights.iter().position(|f| f.request == request)?;
                let flight = w.flights.remove(at);
                self.complete(w, flight, true);
            }
            Action::Lose(request) => {
                let at = w.flights.iter().position(|f| f.request == request)?;
                let flight = w.flights.remove(at);
                b.lost -= 1;
                w.lost_replies |= lost_bit(flight.request, flight.outcome);
                Self::drop_flight(w, flight);
                self.complete(w, flight, false);
            }
        }
        // A pass that a fault cut short does not count against the budget: the
        // next pass tries again, and the faults are budgeted.
        let faulted = matches!(
            action,
            Action::DaemonCrash(_) | Action::WorkerCrash | Action::Lose(_)
        );
        if faulted && last.world.sync != Sync::Idle && n.world.sync == Sync::Idle {
            n.budget.passes += 1;
        }
        if n == *last { None } else { Some(n) }
    }

    fn properties(&self) -> Vec<Property<Self>> {
        properties()
    }
}

impl Login {
    /// What a caller does with a reply: it arrives or is lost.
    fn complete(&self, w: &mut World, flight: Flight, delivered: bool) {
        match flight.request {
            Request::Exchange(r) => {
                let r = usize::from(r);
                if !matches!(w.refreshers[r].step, Step::Exchanging { .. }) {
                    return;
                }
                let Step::Exchanging { token } = w.refreshers[r].step else {
                    return;
                };
                if !delivered {
                    // The reply was lost: the daemon sees an error, lets go of
                    // the lock, and tries again at the next wake.
                    self.release(w, r);
                    w.refreshers[r].step = Step::Idle;
                    self.check_ended(w, r);
                    return;
                }
                match flight.outcome {
                    Outcome::Done => {
                        let new = flight.grant.expect("an exchange returns a grant");
                        w.refreshers[r].step = Step::Persisting { token, new };
                    }
                    Outcome::Refused => {
                        if r != CLI {
                            // The notice follows the stored login: a refusal of
                            // a login the person has since replaced is stale.
                            w.visible = w.canon.is_none_or(|canon| !valid(w, canon));
                            w.refused_seen[r] |= bit(token.stamp);
                            // The owner records it, for every path.
                            let dropped = w.refreshers[r].cancelled
                                && self.mutant == Mutant::CancellationDropsRecord;
                            if r < 2 && !dropped && self.records_refusals() {
                                w.owner_refused[r] = Some(token);
                            }
                        }
                        self.release(w, r);
                        w.refreshers[r].step = Step::Idle;
                        self.check_ended(w, r);
                    }
                    // A server error spent nothing: the next check tries the
                    // same token again.
                    Outcome::Failed => {
                        if r != CLI && self.mutant == Mutant::ServerErrorStopsRenewal && r < 2 {
                            w.owner_refused[r] = Some(token);
                            w.visible = true;
                        }
                        self.release(w, r);
                        w.refreshers[r].step = Step::Idle;
                        self.check_ended(w, r);
                    }
                }
            }
            Request::HarnessExchange => {
                let Harness::Exchanging { token } = w.harness else {
                    return;
                };
                if delivered && flight.outcome == Outcome::Done {
                    let new = flight.grant.expect("an exchange returns a grant");
                    w.harness = Harness::Persisting { token, new };
                } else {
                    w.harness = Harness::Idle;
                }
            }
            Request::State => {
                let Sync::Asked { seen } = w.sync else {
                    return;
                };
                w.sync = if delivered {
                    Sync::Known {
                        seen,
                        copy: flight.grant,
                    }
                } else {
                    Sync::Idle
                };
            }
            Request::Install => {
                if w.sync == Sync::Pushing {
                    w.sync = Sync::Idle;
                }
            }
            Request::Read => {
                let Sync::Reading { seen } = w.sync else {
                    return;
                };
                w.sync = match (delivered, flight.grant) {
                    (true, Some(incoming)) => Sync::Pulled { incoming, seen },
                    _ => Sync::Idle,
                };
            }
        }
    }
}

/// One bit per request kind and outcome, set when a reply of that kind is
/// lost on the way to its caller.
const fn lost_bit(request: Request, outcome: Outcome) -> u16 {
    let kind = match request {
        Request::Exchange(_) => 0,
        Request::HarnessExchange => 1,
        Request::State => 2,
        Request::Install => 3,
        Request::Read => 4,
    };
    1 << (kind
        + match outcome {
            Outcome::Done => 0,
            Outcome::Refused => 5,
            Outcome::Failed => 10,
        })
}

// ---- properties ------------------------------------------------------------

/// Properties production does not satisfy, each with a known-defect test.
const KNOWN_DEFECTS: &[&str] = &[
    "refused_refresh_token_is_not_retried",
    "refresh_token_spent_once",
    "canonical_stays_on_the_signed_in_account",
    "canonical_never_regresses",
    "older_copy_never_replaces_newer",
];

/// The grant the provider will still honour.
fn valid(w: &World, grant: Grant) -> bool {
    let family = usize::from(grant.family);
    !w.revoked[family] && w.latest[family] == grant.stamp
}

fn properties() -> Vec<Property<Login>> {
    vec![
        // G1-1, G1-5, G1-6: nobody spends a refresh token twice.
        Property::always("refresh_token_spent_once", |_, s: &State| {
            !s.world.reuse_unexplained
        }),
        // G2-1: the stored login never moves back, except by an explicit login.
        Property::always("canonical_never_regresses", |_, s: &State| {
            s.world
                .canon
                .is_none_or(|canon| canon.stamp >= s.world.canon_floor)
        }),
        // G2-1: an install never puts an older grant over a newer one.
        Property::always("older_copy_never_replaces_newer", |_, s: &State| {
            !s.world.older_replaced
        }),
        // G2-4: a copy that cannot refresh never becomes the host's login.
        Property::always("stripped_copy_never_replaces_canonical", |_, s: &State| {
            !s.world.stripped_adopted
        }),
        // G1-11: a daemon's handoff never cuts a renewal that has spent the token.
        Property::always("handoff_does_not_cancel_an_exchange", |_, s: &State| {
            !s.world.handoff_cancelled
        }),
        // G1-12: nothing abandons an exchange after its spend.
        Property::always("spent_grant_is_never_abandoned", |_, s: &State| {
            !s.world.abandoned_after_spend
        }),
        // G1-8: a copy that cannot refresh keeps its profile renewed.
        Property::always("live_stripped_copy_has_a_renewer", |m, s: &State| {
            !s.world.copy.is_some_and(|copy| !copy.refresh) || m.renewer(true)
        }),
        // G1-4, G1-8, G1-9, G1-10: a login due is renewed, or the person is told.
        Property::always("login_is_renewed_or_reported", |m, s: &State| {
            if !m.quiescent(s) || s.budget.spends == 0 {
                return true;
            }
            let Some(canon) = s.world.canon else {
                return true;
            };
            if s.world.visible {
                return true;
            }
            valid(&s.world, canon) && !m.harness_due(&s.world, canon)
        }),
        // A login handed back as another process's renewal is not due when it
        // is read: the decision is made at the time of the read.
        Property::always("reuse_never_hands_back_a_due_login", |_, s: &State| {
            !s.world.reused_while_due
        }),
        // A refresh token the provider refused for good is not sent again by
        // the task that saw it refused. Known defect #1832.
        Property::always("refused_refresh_token_is_not_retried", |_, s: &State| {
            !s.world.retried_refused
        }),
        // The sign-in notice follows the login: it stands while the stored
        // login is one the provider refused, and not after the login changed.
        Property::always("sign_in_notice_matches_the_login", |_, s: &State| {
            !s.world.visible || s.world.canon.is_none_or(|canon| !valid(&s.world, canon))
        }),
        // The slot's refusal record follows the stored login, and nothing else:
        // once a check has run since the stored login last changed, whatever it
        // found, the record holds exactly while the stored login's refresh
        // token is the one the provider refused.
        Property::always("refusal_record_follows_the_stored_login", |m, s: &State| {
            !s.world.checked || s.world.owner_refused[0].is_some() == m.expected_record(&s.world)
        }),
        // A usage query that waited for the lock uses a valid replacement login,
        // whether or not it carries a refresh token.
        Property::always("usage_uses_a_valid_replacement", |_, s: &State| {
            !s.world.usage_failed_on_valid_login
        }),
        // A sign-in is asked for only after the provider refused the login.
        Property::always("sign_in_only_after_the_provider_refused", |_, s: &State| {
            !s.world.visible || s.world.revoked.iter().any(|revoked| *revoked)
        }),
        // G2-3: a grant only a session holds reaches the host's login.
        Property::always("live_grant_reaches_canonical", |m, s: &State| {
            if !m.quiescent(s) {
                return true;
            }
            let Some(copy) = s.world.copy else {
                return true;
            };
            let Some(canon) = s.world.canon else {
                return true;
            };
            !(copy.refresh && valid(&s.world, copy) && canon.stamp < copy.stamp)
        }),
        // The login the person signed in with stays the profile's login.
        Property::always(
            "canonical_stays_on_the_signed_in_account",
            |_, s: &State| {
                s.world
                    .canon
                    .is_none_or(|canon| canon.family == s.world.signed_family)
            },
        ),
        // The commit-lock hold covers one read, comparison and rename: no I/O to
        // another process, no wait in a queue, no flush to disk.
        Property::always("commit_lock_is_never_held_across_io", |m, s: &State| {
            !(m.commit_held(&s.world) && Login::waits_on_others(s.world.sync))
        }),
        // Witnesses.
        Property::sometimes("daemon_crash_fired", |_, s: &State| {
            s.world.fired_daemon_crash
        }),
        Property::sometimes("worker_crash_fired", |_, s: &State| {
            s.world.fired_worker_crash
        }),
        Property::sometimes("reply_lost_exchange", |_, s: &State| {
            s.world.lost_replies & lost_bit(Request::Exchange(0), Outcome::Done) != 0
        }),
        Property::sometimes("refusal_lost_exchange", |_, s: &State| {
            s.world.lost_replies & lost_bit(Request::Exchange(0), Outcome::Refused) != 0
        }),
        Property::sometimes("reply_lost_harness_exchange", |_, s: &State| {
            s.world.lost_replies & lost_bit(Request::HarnessExchange, Outcome::Done) != 0
        }),
        Property::sometimes("reply_lost_state", |_, s: &State| {
            s.world.lost_replies & lost_bit(Request::State, Outcome::Done) != 0
        }),
        Property::sometimes("reply_lost_install", |_, s: &State| {
            s.world.lost_replies & lost_bit(Request::Install, Outcome::Done) != 0
        }),
        Property::sometimes("reply_lost_read", |_, s: &State| {
            s.world.lost_replies & lost_bit(Request::Read, Outcome::Done) != 0
        }),
        Property::sometimes("exchange_renews", |_, s: &State| s.world.renewed),
        Property::sometimes("reuse_skips_exchange", |_, s: &State| s.world.reuse_skipped),
        Property::sometimes("copy_installed", |_, s: &State| s.world.installed),
        Property::sometimes("copy_adopted", |_, s: &State| s.world.adopted),
        Property::sometimes("stale_lock_broken", |_, s: &State| s.world.stale_broken),
        Property::sometimes("grant_lost_then_sign_in", |_, s: &State| {
            s.world.visible && s.world.lost != 0
        }),
        // A usage query renewed the login through the owner.
        Property::sometimes("usage_query_renews", |_, s: &State| s.world.usage_renewed),
        // The renewal owner sat out a due login whose refresh token it saw
        // refused: a later decision returned `Refused`, so the retry is
        // skipped, not merely absent.
        Property::sometimes("refused_token_is_skipped", |_, s: &State| {
            s.world.skipped_refused
        }),
        Property::sometimes("commit_times_out", |_, s: &State| s.world.commit_timed_out),
    ]
}

impl Login {
    /// The fault witnesses this scenario must reach, derived from what it can
    /// do: both crashes, and a lost reply for each kind of request it can
    /// send. Adding an action to a scenario's budget adds its witnesses.
    fn fault_witnesses(&self) -> Vec<&'static str> {
        let b = &self.budget;
        let mut witnesses = vec!["daemon_crash_fired", "worker_crash_fired"];
        let refreshes =
            b.spends > 0 && b.ticks > 0 && self.renewer(true) && self.env.rule.is_some();
        if refreshes {
            witnesses.push("reply_lost_exchange");
            // A spend whose result was lost leaves a refresh token the next
            // spend finds spent: the provider refuses it, and the refusal
            // too can be lost.
            if b.spends > 1 {
                witnesses.push("refusal_lost_exchange");
            }
        }
        // A pass asks the worker for its snapshot. It pushes when the host's
        // login is newer than the copy, and pulls when the copy is newer.
        let copy_refreshes = b.harness_spends > 0
            && b.ticks > 0
            && self
                .init
                .iter()
                .any(|init| init.copy.is_some_and(|copy| copy.refresh));
        let copy_ahead = self.init.iter().any(|init| {
            init.copy
                .is_some_and(|copy| init.canon.is_none_or(|canon| copy.stamp > canon.stamp))
        });
        if b.passes > 0 {
            witnesses.push("reply_lost_state");
            if refreshes || b.logins > 0 {
                witnesses.push("reply_lost_install");
            }
            if copy_refreshes || copy_ahead {
                witnesses.push("reply_lost_read");
            }
        }
        if copy_refreshes {
            witnesses.push("reply_lost_harness_exchange");
        }
        witnesses
    }
}

// ---- tests -----------------------------------------------------------------

/// Single-threaded breadth-first search: deterministic, shortest paths.
fn run(model: Login) -> impl Checker<Login> {
    model.checker().threads(1).spawn_bfs().join()
}

/// The actions of a counterexample, for the test output.
fn actions_of(path: stateright::Path<State, Action>) -> Vec<Action> {
    path.into_actions()
}

/// The reachability witnesses a scenario must reach, besides the faults.
fn required_witnesses(name: &str, kind: HarnessKind) -> Vec<&'static str> {
    match name {
        "refresh" => vec![
            "exchange_renews",
            "reuse_skips_exchange",
            "grant_lost_then_sign_in",
            "copy_installed",
        ],
        "handoff" => vec!["exchange_renews"],
        // Only Claude's production path records a refusal to skip.
        "schedule" | "refusal" if kind == HarnessKind::Claude => vec!["refused_token_is_skipped"],
        "usage" if kind == HarnessKind::Claude => {
            vec!["usage_query_renews", "refused_token_is_skipped"]
        }
        "usage" => vec!["usage_query_renews"],
        "adoption" => vec!["copy_adopted"],
        "copies" => {
            if kind.copies_omit_refresh_token() {
                vec!["exchange_renews"]
            } else {
                vec!["exchange_renews", "copy_adopted"]
            }
        }
        _ => Vec::new(),
    }
}

/// Every property holds on one scenario, except the listed known defects, and
/// the scenario fires every fault and reaches its witnesses.
fn check_scenario(name: &str, model: Login, known: &[&str]) {
    let started = std::time::Instant::now();
    let kind = model.env.kind;
    crate::model_check::assert_acyclic(&model);
    let properties = model.properties();
    let faults = model.fault_witnesses();
    let checker = run(model);
    for property in properties {
        if matches!(property.expectation, stateright::Expectation::Always)
            && !known.contains(&property.name)
        {
            checker.assert_no_discovery(property.name);
        }
    }
    for witness in faults.iter().chain(&required_witnesses(name, kind)) {
        assert!(
            checker.discovery(witness).is_some(),
            "scenario {name} on {kind:?} never reaches {witness}"
        );
    }
    println!(
        "{name} on {kind:?}: {} states, {} unique, {:?}",
        checker.state_count(),
        checker.unique_state_count(),
        started.elapsed()
    );
}

/// The shortest run to a state that breaks `property` (or shows it, for a
/// witness), by breadth-first search. The checker's own path is a valid one but
/// not the shortest.
fn shortest(model: &Login, property: &str) -> Option<Vec<Action>> {
    let property = model
        .properties()
        .into_iter()
        .find(|candidate| candidate.name == property)?;
    let hit = |state: &State| match property.expectation {
        stateright::Expectation::Always => !(property.condition)(model, state),
        _ => (property.condition)(model, state),
    };
    let mut seen: HashMap<State, usize> = HashMap::new();
    // (state, parent, action)
    let mut order: Vec<(State, usize, Option<Action>)> = Vec::new();
    for init in model.init_states() {
        if seen.insert(init.clone(), order.len()).is_none() {
            order.push((init, usize::MAX, None));
        }
    }
    let mut next = 0;
    while next < order.len() {
        let state = order[next].0.clone();
        if hit(&state) {
            let mut path = Vec::new();
            let mut at = next;
            while let Some(action) = order[at].2 {
                path.push(action);
                at = order[at].1;
            }
            path.reverse();
            return Some(path);
        }
        let mut actions = Vec::new();
        model.actions(&state, &mut actions);
        for action in actions {
            if let Some(successor) = model.next_state(&state, action)
                && seen.insert(successor.clone(), order.len()).is_none()
            {
                order.push((successor, next, Some(action)));
            }
        }
        next += 1;
    }
    None
}

/// The model finds a counterexample to `property`; print its shortest run.
fn finds(name: &str, model: Login, property: &'static str) {
    let checker = run(model.clone());
    let _ = actions_of(checker.assert_any_discovery(property));
    let path = shortest(&model, property).expect("the checker found a run");
    println!("{name} -> {property} in {} steps: {path:?}", path.len());
}

/// No scenario or test can turn a fault off: the model refuses to start.
#[test]
#[should_panic(expected = "may not disable a fault")]
fn login_refresh_machine_with_a_fault_off_is_refused() {
    let mut model = Login::refresh(HarnessKind::Claude, Mutant::None);
    model.budget.lost = 0;
    let _ = model.init_states();
}

const KINDS: [HarnessKind; 4] = [
    HarnessKind::Claude,
    HarnessKind::Codex,
    HarnessKind::Kimi,
    HarnessKind::Muse,
];

/// What the harness's production path does with a refused refresh token: only
/// Claude's records it (#1832). The others send it again, which the model
/// shows as this property failing; see
/// `login_refresh_machine_known_defect_other_harnesses_retry_a_refused_token`.
fn known_retries(kind: HarnessKind) -> &'static [&'static str] {
    if kind == HarnessKind::Claude {
        &[]
    } else {
        &["refused_refresh_token_is_not_retried"]
    }
}

#[test]
fn login_refresh_machine_refresh_scenario() {
    for kind in KINDS {
        check_scenario("refresh", Login::refresh(kind, Mutant::None), &[]);
    }
}

#[test]
fn login_refresh_machine_outsider_scenario() {
    for kind in KINDS {
        check_scenario("outsider", Login::outsider(kind, Mutant::None), &[]);
    }
}

#[test]
fn login_refresh_machine_schedule_scenario() {
    for kind in KINDS {
        check_scenario(
            "schedule",
            Login::schedule(kind, Mutant::None),
            known_retries(kind),
        );
    }
}

#[test]
fn login_refresh_machine_refusal_scenario() {
    for kind in KINDS {
        let mut known = known_retries(kind).to_vec();
        if kind != HarnessKind::Codex {
            known.extend([
                "canonical_never_regresses",
                "canonical_stays_on_the_signed_in_account",
                "live_grant_reaches_canonical",
            ]);
        }
        check_scenario("refusal", Login::refusal(kind, Mutant::None), &known);
    }
}

#[test]
fn login_refresh_machine_access_only_scenario() {
    check_scenario(
        "access_only",
        Login::access_only(HarnessKind::Claude, Mutant::None),
        &[
            "canonical_never_regresses",
            "canonical_stays_on_the_signed_in_account",
            "live_grant_reaches_canonical",
        ],
    );
}

/// What `refresh_decision` answers for the login reread under the lock, when it
/// cannot be refreshed: use it if its access token is good, else there is
/// nothing to renew.
#[test]
fn login_refresh_machine_reuses_a_replacement_that_cannot_refresh() {
    let rule = RefreshRule::AT_EXPIRY;
    let facts = |refreshable, expires_at_ms, refusal| GrantFacts {
        refreshable,
        expires_at_ms: Some(expires_at_ms),
        lifetime_ms: None,
        refusal,
        access_present: true,
        refresh_fingerprint: None,
        refused_fingerprint: None,
    };
    // The login the caller read has expired.
    let first = facts(true, 10, Refusal::None);
    let decide =
        |reread: GrantFacts| refresh_decision(rule, &first, 100, Admission::Open, Some(&reread));
    // A valid access-only login: used.
    assert_eq!(
        decide(facts(false, 1_000, Refusal::None)),
        RefreshDecision::Reuse
    );
    // Expired, or one a session was refused on: nothing to use or renew.
    for reread in [
        facts(false, 50, Refusal::None),
        facts(false, 1_000, Refusal::Refused),
        GrantFacts {
            access_present: false,
            ..facts(false, 1_000, Refusal::None)
        },
    ] {
        assert_eq!(decide(reread), RefreshDecision::Wait { due_at_ms: None });
    }
    // The first, unlocked read goes through the same decision. A caller that
    // needs a token now (the usage rule) takes a usable login as it finds it,
    // refreshable or not, with an expiry or without one.
    let read = |facts: GrantFacts| refresh_decision(rule, &facts, 100, Admission::Open, None);
    assert_eq!(
        read(facts(false, 1_000, Refusal::None)),
        RefreshDecision::Reuse
    );
    assert_eq!(
        read(GrantFacts {
            expires_at_ms: None,
            ..facts(true, 0, Refusal::None)
        }),
        RefreshDecision::Reuse
    );
    // Expired, refused or absent: nothing it can serve with.
    for unusable in [
        facts(false, 50, Refusal::None),
        facts(false, 1_000, Refusal::Refused),
        GrantFacts {
            access_present: false,
            ..facts(false, 1_000, Refusal::None)
        },
    ] {
        assert_eq!(read(unusable), RefreshDecision::Wait { due_at_ms: None });
    }
    // A caller that renews ahead of expiry does not take a login that is not due.
    let scheduled = RefreshRule {
        use_now: false,
        ..rule
    };
    assert_eq!(
        refresh_decision(
            scheduled,
            &facts(false, 1_000, Refusal::None),
            100,
            Admission::Open,
            None
        ),
        RefreshDecision::Wait { due_at_ms: None }
    );
    // The caller had no reason to renew: nothing to reuse either.
    let current = facts(true, 1_000, Refusal::None);
    assert_eq!(
        refresh_decision(
            rule,
            &current,
            100,
            Admission::Open,
            Some(&facts(false, 1_000, Refusal::None))
        ),
        RefreshDecision::Wait { due_at_ms: None }
    );
}

#[test]
fn login_refresh_machine_signout_scenario() {
    for kind in KINDS {
        check_scenario(
            "signout",
            Login::signout(kind, Mutant::None),
            known_retries(kind),
        );
    }
}

#[test]
fn login_refresh_machine_usage_scenario() {
    for kind in KINDS {
        check_scenario(
            "usage",
            Login::usage(kind, Mutant::None),
            known_retries(kind),
        );
    }
}

#[test]
fn login_refresh_machine_handoff_scenario() {
    for kind in KINDS {
        check_scenario("handoff", Login::handoff(kind, Mutant::None), &[]);
    }
}

#[test]
fn login_refresh_machine_disabled_scenario() {
    // Only Claude's copies cannot refresh: the others renew through the copy.
    check_scenario(
        "disabled",
        Login::disabled(HarnessKind::Claude, Mutant::None),
        &[],
    );
}

#[test]
fn login_refresh_machine_adoption_scenario() {
    for kind in KINDS {
        check_scenario("adoption", Login::adoption(kind, Mutant::None), &[]);
    }
}

/// Claude's copies carry no refresh token, so only the daemon spends it. The
/// other harnesses' copies do (#1824, known defect below).
#[test]
fn login_refresh_machine_copies_scenario() {
    check_scenario(
        "copies",
        Login::copies(HarnessKind::Claude, Mutant::None),
        &[],
    );
    for kind in [HarnessKind::Kimi, HarnessKind::Muse] {
        check_scenario(
            "copies",
            Login::copies(kind, Mutant::None),
            &["refresh_token_spent_once"],
        );
    }
}

/// An account switch: where a copy of the old account can refresh, it can
/// come back over the new login.
#[test]
fn login_refresh_machine_switch_scenario() {
    check_scenario(
        "switch",
        Login::switch(HarnessKind::Claude, Mutant::None),
        &[],
    );
    for kind in [HarnessKind::Codex, HarnessKind::Kimi, HarnessKind::Muse] {
        check_scenario("switch", Login::switch(kind, Mutant::None), KNOWN_DEFECTS);
    }
}

// -- mutants: one removed rule each, a past defect reintroduced ---------------

/// A mutant, the property it breaks, and the scenario that shows it.
type MutantCase = (Mutant, &'static str, fn(Mutant) -> Login);

/// One mutant per catalogued defect that a pure decision can express: the
/// property it breaks, the scenario that shows it. Each scenario holds that
/// property without the mutant.
fn mutants() -> Vec<MutantCase> {
    vec![
        (
            Mutant::CopiesKeepRefreshToken,
            "refresh_token_spent_once",
            |m| Login::copies(HarnessKind::Claude, m),
        ),
        (Mutant::NoRereadUnderLock, "refresh_token_spent_once", |m| {
            Login::refresh(HarnessKind::Claude, m)
        }),
        (Mutant::NoRereadUnderLock, "refresh_token_spent_once", |m| {
            Login::refresh(HarnessKind::Kimi, m)
        }),
        (Mutant::LockKeyedByAlias, "refresh_token_spent_once", |m| {
            Login::refresh(HarnessKind::Claude, m)
        }),
        (Mutant::LockKeyedByAlias, "refresh_token_spent_once", |m| {
            Login::refresh(HarnessKind::Muse, m)
        }),
        (
            Mutant::InstallWithoutReread,
            "older_copy_never_replaces_newer",
            |m| Login::switch(HarnessKind::Codex, m).with_commit_lock(CommitLock::Local),
        ),
        (Mutant::AdoptsOlderCopy, "canonical_never_regresses", |m| {
            Login::switch(HarnessKind::Codex, m).with_commit_lock(CommitLock::Local)
        }),
        (
            Mutant::CanonicalAdoptsStrippedCopy,
            "stripped_copy_never_replaces_canonical",
            |m| Login::adoption(HarnessKind::Claude, m),
        ),
        (
            Mutant::CanonicalNeverAdoptsCopies,
            "live_grant_reaches_canonical",
            |m| Login::adoption(HarnessKind::Claude, m),
        ),
        (
            Mutant::CanonicalNeverAdoptsCopies,
            "live_grant_reaches_canonical",
            |m| Login::adoption(HarnessKind::Kimi, m),
        ),
        (
            Mutant::RenewalIgnoresAdmission,
            "handoff_does_not_cancel_an_exchange",
            |m| Login::handoff(HarnessKind::Claude, m),
        ),
        (
            Mutant::ExchangeDeadline,
            "spent_grant_is_never_abandoned",
            |m| Login::refresh(HarnessKind::Claude, m),
        ),
        (
            Mutant::NoRenewerForLiveCopies,
            "live_stripped_copy_has_a_renewer",
            |m| Login::disabled(HarnessKind::Claude, m),
        ),
        (
            Mutant::NoRenewerForLiveCopies,
            "login_is_renewed_or_reported",
            |m| Login::disabled(HarnessKind::Claude, m),
        ),
        (
            Mutant::RenewalDropsSchedule,
            "login_is_renewed_or_reported",
            |m| Login::schedule(HarnessKind::Claude, m),
        ),
        (
            Mutant::DueRuleNeverFires,
            "login_is_renewed_or_reported",
            |m| Login::refresh(HarnessKind::Claude, m),
        ),
        (
            Mutant::StaleClock,
            "reuse_never_hands_back_a_due_login",
            |m| Login::refresh(HarnessKind::Claude, m),
        ),
        (
            Mutant::RetriesRefusedToken,
            "refused_refresh_token_is_not_retried",
            |m| Login::schedule(HarnessKind::Claude, m),
        ),
        (
            Mutant::UsagePathBypassesOwner,
            "refused_refresh_token_is_not_retried",
            |m| Login::usage(HarnessKind::Claude, m),
        ),
        (
            Mutant::RejectsAccessOnlyReplacement,
            "usage_uses_a_valid_replacement",
            |m| Login::access_only(HarnessKind::Claude, m),
        ),
        (
            Mutant::VanishedLoginKeepsRecord,
            "refusal_record_follows_the_stored_login",
            |m| Login::signout(HarnessKind::Claude, m),
        ),
        (
            Mutant::UnreadableLoginClearsRecord,
            "refusal_record_follows_the_stored_login",
            |m| Login::signout(HarnessKind::Claude, m),
        ),
        (
            Mutant::FirstReadRejectsReplacement,
            "usage_uses_a_valid_replacement",
            |m| Login::access_only(HarnessKind::Claude, m),
        ),
        (
            Mutant::CancellationDropsRecord,
            "refused_refresh_token_is_not_retried",
            |m| Login::usage(HarnessKind::Claude, m),
        ),
        (
            Mutant::ServerErrorStopsRenewal,
            "sign_in_only_after_the_provider_refused",
            |m| Login::usage(HarnessKind::Claude, m),
        ),
        (
            Mutant::NoticeSurvivesLogin,
            "sign_in_notice_matches_the_login",
            |m| Login::refusal(HarnessKind::Claude, m),
        ),
        (
            Mutant::DeferralReportedAsSignIn,
            "sign_in_only_after_the_provider_refused",
            |m| Login::handoff(HarnessKind::Claude, m),
        ),
        (
            Mutant::CommitLockAcrossIo,
            "commit_lock_is_never_held_across_io",
            |m| Login::outsider(HarnessKind::Codex, m).with_commit_lock(CommitLock::Local),
        ),
        (
            Mutant::CommitLockBeforeQueue,
            "commit_lock_is_never_held_across_io",
            |m| Login::switch(HarnessKind::Codex, m).with_commit_lock(CommitLock::Local),
        ),
        (
            Mutant::FlushInsideCommitLock,
            "commit_lock_is_never_held_across_io",
            |m| Login::switch(HarnessKind::Codex, m).with_commit_lock(CommitLock::Local),
        ),
    ]
}

#[test]
fn login_refresh_machine_mutants() {
    for (mutant, property, scenario) in mutants() {
        run(scenario(Mutant::None)).assert_no_discovery(property);
        finds(
            &format!("{mutant:?} on {:?}", scenario(mutant).env.kind),
            scenario(mutant),
            property,
        );
    }
}

// -- known defects -------------------------------------------------------------

/// Where a session's copy holds the refresh token (every harness but Claude),
/// the copy's harness and the daemon both spend one single-use token. Known
/// defect #1824; the daemon cannot strip the other harnesses' copies until it is
/// verified that they run from a copy without one.
#[test]
fn login_refresh_machine_known_defect_copies_spend_the_refresh_token_twice() {
    run(Login::copies(HarnessKind::Claude, Mutant::None))
        .assert_no_discovery("refresh_token_spent_once");
    for kind in [HarnessKind::Codex, HarnessKind::Kimi, HarnessKind::Muse] {
        finds(
            "copies",
            Login::copies(kind, Mutant::None),
            "refresh_token_spent_once",
        );
    }
}

/// After the person signs in to another account, a refresh of the old
/// account's copy is newer than the new login, and the pull makes it the
/// profile's login again. Freshness orders the copies and knows no account.
/// Known defect #1830.
#[test]
fn login_refresh_machine_known_defect_an_account_switch_is_undone_by_a_refreshed_copy() {
    run(Login::switch(HarnessKind::Claude, Mutant::None))
        .assert_no_discovery("canonical_stays_on_the_signed_in_account");
    for kind in [HarnessKind::Codex, HarnessKind::Kimi, HarnessKind::Muse] {
        finds(
            "switch",
            Login::switch(kind, Mutant::None),
            "canonical_stays_on_the_signed_in_account",
        );
    }
}

/// A pull decides under the profile's lock and writes a moment later. The
/// person's own `login` writes outside every lock Mjolnir takes, so it can land
/// between, and the pull writes the old copy over the new login. The window is
/// microseconds. Known limit for every harness whose login takes no lock
/// Mjolnir holds: Codex (its commit lock, `auth.json.lock`, is not taken, see
/// #1839), Kimi, Muse and Claude.
///
/// Taking Codex's commit lock closes it in the model, and a hold that queues,
/// flushes or waits on another process loses grants instead; see
/// `login_refresh_machine_commit_lock_guidance`.
#[test]
fn login_refresh_machine_known_defect_an_adopt_overwrites_a_login_written_during_it() {
    for kind in [HarnessKind::Codex, HarnessKind::Kimi, HarnessKind::Muse] {
        finds(
            "switch",
            Login::switch(kind, Mutant::None),
            "canonical_never_regresses",
        );
    }
}

/// Guidance for a design not taken (#1839): with a short hold of Codex's
/// commit lock the lost update above has no counterexample for Codex, and the
/// property that the hold covers no I/O, queue or flush is what a later attempt
/// must keep (its mutants are in `mutants()`).
#[test]
fn login_refresh_machine_commit_lock_guidance() {
    run(Login::switch(HarnessKind::Codex, Mutant::None).with_commit_lock(CommitLock::Local))
        .assert_no_discovery("canonical_never_regresses");
}

/// A renewal writes its new login without comparing it with what the file
/// holds, so a login the person made while it ran is overwritten by the
/// renewal of the account they left. Codex's own commit compares first, and
/// drops the new tokens instead. Known defect #1831.
#[test]
fn login_refresh_machine_known_defect_a_login_during_a_renewal_is_overwritten() {
    run(Login::refreshing_login(HarnessKind::Codex, Mutant::None))
        .assert_no_discovery("canonical_never_regresses");
    for kind in [HarnessKind::Claude, HarnessKind::Kimi, HarnessKind::Muse] {
        finds(
            "refreshing_login",
            Login::refreshing_login(kind, Mutant::None),
            "canonical_never_regresses",
        );
    }
}

/// Known defect (#1860): the daemon's Codex,
/// Kimi and Muse renewals pass no refused fingerprint, so they send a refused
/// refresh token again at every interval. Flip this test when they record it.
#[test]
fn login_refresh_machine_known_defect_other_harnesses_retry_a_refused_token() {
    for kind in KINDS
        .into_iter()
        .filter(|kind| *kind != HarnessKind::Claude)
    {
        let checker = run(Login::schedule(kind, Mutant::None));
        assert!(
            checker
                .discovery("refused_refresh_token_is_not_retried")
                .is_some(),
            "{kind:?}"
        );
    }
}

/// For Claude, a refusal of a refresh token (HTTP 400, 401 or 403) stops every exchange of that token, by the scheduled check and by the
/// usage query alike, until the stored login changes (#1832). A server error
/// stops nothing.
#[test]
fn login_refresh_machine_a_refused_refresh_token_is_not_retried() {
    let checker = run(Login::schedule(HarnessKind::Claude, Mutant::None));
    checker.assert_no_discovery("refused_refresh_token_is_not_retried");
    checker.assert_no_discovery("sign_in_notice_matches_the_login");
    assert!(checker.discovery("grant_lost_then_sign_in").is_some());
    assert!(checker.discovery("refused_token_is_skipped").is_some());
    let checker = run(Login::usage(HarnessKind::Claude, Mutant::None));
    checker.assert_no_discovery("refused_refresh_token_is_not_retried");
    checker.assert_no_discovery("sign_in_only_after_the_provider_refused");
    assert!(checker.discovery("usage_query_renews").is_some());
    assert!(checker.discovery("refused_token_is_skipped").is_some());
}

/// Where the provider does not rotate refresh tokens, copies cannot diverge,
/// and the properties that depend on rotation are vacuous: no spend is
/// refused, so no grant is lost.
#[test]
fn login_refresh_machine_without_rotation_no_grant_is_lost() {
    let mut model = Login::copies(HarnessKind::Codex, Mutant::None);
    model.env.rotates = false;
    let checker = run(model);
    checker.assert_no_discovery("refresh_token_spent_once");
    checker.assert_no_discovery("grant_lost_then_sign_in");
}

/// The worst case for a Claude renewal: the daemon, and the `claude auth login`
/// child it runs, die after the provider spent the refresh token and before the
/// new login reached the file. Nothing can reverse the spend; the profile holds
/// a spent token, the next renewal is refused, and the person is told to sign in
/// again.
#[test]
fn login_refresh_machine_a_crash_between_spend_and_persist_ends_in_sign_in_needed() {
    let model = Login::schedule(HarnessKind::Claude, Mutant::None);
    let mut state = model.init_states().remove(0);
    let step = |state: &mut State, action| {
        *state = model.next_state(state, action).expect("an enabled action");
    };
    step(&mut state, Action::Tick);
    step(&mut state, Action::Wake(0));
    step(&mut state, Action::Acquire(0));
    step(&mut state, Action::Decide(0));
    // The exchange has spent the token: the reply is in flight, the file is
    // unchanged.
    assert_eq!(state.world.canon, Some(OLD));
    step(&mut state, Action::DaemonCrash(0));
    assert_eq!(
        state.world.canon,
        Some(OLD),
        "the new login was never stored"
    );
    assert_ne!(state.world.lost & bit(OLD.stamp), 0);
    assert!(!state.world.visible);
    // The restarted daemon finds the login still due, spends the spent token,
    // and the provider refuses it.
    step(&mut state, Action::BreakStale(0));
    step(&mut state, Action::Wake(0));
    step(&mut state, Action::Acquire(0));
    step(&mut state, Action::Decide(0));
    step(&mut state, Action::Deliver(Request::Exchange(0)));
    assert!(state.world.visible, "the person is told to sign in again");
    assert!(state.world.revoked[0]);
    assert!(!state.world.reuse_unexplained);
}

/// Mutating Mjolnir's holds of the commit lock: a hold across the worker's
/// replies makes a native commit wait out its bound and drop the grant it
/// just obtained.
#[test]
fn login_refresh_machine_commit_lock_held_across_io_loses_a_grant() {
    let base =
        Login::outsider(HarnessKind::Codex, Mutant::None).with_commit_lock(CommitLock::Local);
    run(base).assert_no_discovery("commit_times_out");
    finds(
        "across io",
        Login::outsider(HarnessKind::Codex, Mutant::CommitLockAcrossIo)
            .with_commit_lock(CommitLock::Local),
        "commit_times_out",
    );
}

// -- coverage of the catalogue -----------------------------------------------

/// Properties that guide a design not taken. They are vacuous in every
/// scenario, because nothing takes Codex's commit lock, and are exercised only
/// by the scenarios that set `CommitLock::Local` explicitly.
const GUIDANCE: &[(&str, &str)] = &[(
    "commit_lock_is_never_held_across_io",
    "guidance for a design not taken (#1839): a hold of Codex's auth.json.lock must cover one \
     read, comparison and rename, and no reply, queue or flush",
)];

/// The properties each mutant, a known defect or a reason covers.
const NO_MUTANT: &[(&str, &str)] = &[(
    "canonical_stays_on_the_signed_in_account",
    "known defect: freshness orders copies and knows no account, so there is no production \
         decision to remove; the fix adds one",
)];

#[test]
fn login_refresh_machine_every_property_has_a_mutant_or_a_reason() {
    let covered: Vec<&str> = mutants().iter().map(|(_, property, _)| *property).collect();
    for property in properties() {
        if matches!(property.expectation, stateright::Expectation::Sometimes) {
            continue;
        }
        let name = property.name;
        assert!(
            covered.contains(&name)
                || NO_MUTANT.iter().any(|(listed, _)| *listed == name)
                || GUIDANCE.iter().any(|(listed, _)| *listed == name),
            "property {name} has no mutant, listed reason or guidance note"
        );
    }
}

/// What covers one row of the defect catalogue (G1 and G2).
enum Row {
    Mutant(Mutant),
    /// The catalogue marks it as needing a real lock, Keychain, subprocess or
    /// file: an integration test pins it, not the model.
    Integration(&'static str),
    /// The decision belongs to another model, or has nothing to mutate.
    Reason(&'static str),
}

/// Every G1 and G2 row of `.agents/docs/login-model/login-defect-catalogue.md`.
fn rows() -> Vec<(&'static str, Row)> {
    use Row::{Integration, Mutant as M, Reason};
    vec![
        ("G1-1", M(Mutant::CopiesKeepRefreshToken)),
        (
            "G1-2",
            Integration("Kimi's vendor lock directory: locking.rs tests"),
        ),
        (
            "G1-3",
            Integration("Codex rewrites a link's target: tests/e2e/codex_linked_login.py"),
        ),
        ("G1-4", M(Mutant::DueRuleNeverFires)),
        ("G1-5", M(Mutant::NoRereadUnderLock)),
        ("G1-6", M(Mutant::CopiesKeepRefreshToken)),
        ("G1-7", Integration("macOS Keychain")),
        ("G1-8", M(Mutant::NoRenewerForLiveCopies)),
        ("G1-9", M(Mutant::RenewalDropsSchedule)),
        ("G1-10", M(Mutant::NoRereadUnderLock)),
        ("G1-11", M(Mutant::RenewalIgnoresAdmission)),
        ("G1-12", M(Mutant::ExchangeDeadline)),
        ("G1-13", Integration("a Windows host without claude.cmd")),
        (
            "G1-14",
            Reason(
                "the prompt delivery after another daemon's renewal is a timing property of \
                 the 60 s tick and the wake, and the delivery model (L2) owns the trigger",
            ),
        ),
        ("G1-15", Integration("Muse's lock and refresh endpoint")),
        ("G1-16", Integration("Codex app-server's cached failure")),
        ("G2-1", M(Mutant::InstallWithoutReread)),
        (
            "G2-2",
            Reason("RejectedLogins: the delivery model (L2) owns the refusal record"),
        ),
        ("G2-3", M(Mutant::CanonicalNeverAdoptsCopies)),
        ("G2-4", M(Mutant::CanonicalAdoptsStrippedCopy)),
        ("G2-5", Integration("OpenCode's database")),
        (
            "G2-6",
            Reason("retired: mcode no longer copies an OAuth login"),
        ),
        (
            "G2-7",
            Reason("the RQL engine's copy staging has no decision in the sync or refresh slots"),
        ),
        (
            "G2-8",
            Integration("a linked login's ownership on a staged home: custody (L3)"),
        ),
    ]
}

#[test]
fn login_refresh_machine_every_pure_row_has_a_mutant() {
    let tested: Vec<Mutant> = mutants().iter().map(|(mutant, _, _)| *mutant).collect();
    let rows = rows();
    for group in [("G1", 16), ("G2", 8)] {
        for number in 1..=group.1 {
            let id = format!("{}-{number}", group.0);
            assert!(
                rows.iter().any(|(row, _)| *row == id),
                "catalogue row {id} is not listed"
            );
        }
    }
    for (id, row) in &rows {
        match row {
            Row::Mutant(mutant) => assert!(
                tested.contains(mutant),
                "row {id} names {mutant:?}, which no mutant test runs"
            ),
            Row::Integration(why) | Row::Reason(why) => {
                assert!(!why.is_empty(), "row {id} has no stated reason");
            }
        }
    }
    // The mutants that guard the lock and install rules beyond the rows.
    for mutant in [
        Mutant::LockKeyedByAlias,
        Mutant::AdoptsOlderCopy,
        Mutant::DeferralReportedAsSignIn,
        Mutant::StaleClock,
        Mutant::RetriesRefusedToken,
        Mutant::UsagePathBypassesOwner,
        Mutant::ServerErrorStopsRenewal,
        Mutant::CancellationDropsRecord,
        Mutant::VanishedLoginKeepsRecord,
        Mutant::UnreadableLoginClearsRecord,
        Mutant::RejectsAccessOnlyReplacement,
        Mutant::FirstReadRejectsReplacement,
        Mutant::NoticeSurvivesLogin,
        Mutant::CommitLockAcrossIo,
        Mutant::CommitLockBeforeQueue,
        Mutant::FlushInsideCommitLock,
    ] {
        assert!(tested.contains(&mutant), "{mutant:?} has no mutant test");
    }
}
