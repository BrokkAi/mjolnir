//! Queue ownership and review admission around a child's ended turn.
use super::fault_budget::{Fault, FaultBudget};
use super::*;
use crate::relay::RelaySnapshot;
use crate::subagent::SubagentHandback;
use stateright::{Checker, Model, Property};

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct State {
    faults: FaultBudget,
    reviewer: bool,
    legacy: bool,
    successor_active: bool,
    projection_fresh: bool,
    noticed_turn: Option<u64>,
    observed_notice: Option<u64>,
    review_reply: bool,
    reconcile_reply: Option<(bool, bool)>,
    reconciled_review: Option<(bool, bool)>,
    // Review and worker queue facts survive a daemon restart.
    review_open: bool,
    review_unknown: bool,
    review_opened: bool,
    queued: bool,
    revision: u8,
    local_recorded: bool,
    local_cached: bool,
    // These are coordinator and worker volatile observations.
    daemon_up: bool,
    worker_up: bool,
    query_reply: Option<(u8, bool, bool, Option<u64>)>,
    observed_revision: Option<u8>,
    observed_queue: bool,
    observed_review: bool,
    recovery_waits: bool,
    judged: bool,
    judged_during_queue: bool,
    judged_during_review: bool,
    judged_during_observed_review: bool,
    local_result_needs_cache: bool,
    local_reply: bool,
    attempted_local: bool,
    accepted_during_review: bool,
    attempted_finish: bool,
    local_reported_while_blocked: bool,
}
macro_rules! gate_actions {
    ($($action:ident => [$($fault:ident),*]),* $(,)?) => {
        #[derive(Clone, Debug, PartialEq, Eq)]
        enum Action { $($action),* }
        impl Action {
            fn all() -> &'static [Self] { &[$(Self::$action),*] }
            fn required_faults(&self) -> &'static [Fault] { match self { $(Self::$action => &[$(Fault::$fault),*]),* } }
        }
    };
}
gate_actions! {
    CrashDaemon => [DaemonCrash], RestartDaemon => [],
    CrashWorker => [WorkerCrash], RestartWorker => [],
    QueryWorker => [Query], QueryReply => [], LoseQueryReply => [],
    CloseReview => [], ResolveUnknown => [], StartSuccessor => [], CatchUpView => [], NoticeSuccessor => [], OpenReview => [ReviewOpen], ReviewOpenReply => [], LoseReviewOpenReply => [], ResolveQueue => [],
    ReconcileQuery => [ReconcileReview], ReconcileReply => [], LoseReconcileReply => [],
    Judge => [], LocalHandback => [LocalHandback], CacheLocalResult => [],
    LocalHandbackReply => [], LoseLocalHandbackReply => [], LocalFinish => [],
}
#[derive(Clone, Copy, PartialEq, Eq)]
enum Mutant {
    None,
    IgnoreReview,
    IgnoreQueue,
    ReviewerIgnoresQueue,
    LocalIgnoresReview,
    FinishIgnoresReview,
    ForgetQueuedOnCrash,
    JudgeStalls,
}
struct GateModel {
    mutant: Mutant,
    inspect_stale_review: bool,
    local: bool,
}
impl GateModel {
    fn enabled_action(&self, a: &Action) -> bool {
        match a {
            Action::LocalHandback
            | Action::CacheLocalResult
            | Action::LocalHandbackReply
            | Action::LoseLocalHandbackReply
            | Action::LocalFinish => self.local,
            Action::CrashDaemon
            | Action::RestartDaemon
            | Action::CrashWorker
            | Action::RestartWorker => true,
            _ => !self.local,
        }
    }
    fn required_faults(&self) -> u64 {
        Action::all()
            .iter()
            .filter(|a| self.enabled_action(a))
            .flat_map(Action::required_faults)
            .fold(0, |mask, fault| mask | fault.bit())
    }
}
impl Model for GateModel {
    type State = State;
    type Action = Action;
    fn init_states(&self) -> Vec<State> {
        let required = self.required_faults();
        [false, true]
            .into_iter()
            .flat_map(|reviewer| (0..3).map(move |review| (reviewer, review)))
            .flat_map(|(reviewer, review)| {
                [false, true].map(move |legacy| (reviewer, review, legacy))
            })
            .map(|(reviewer, review, legacy)| State {
                faults: FaultBudget::new(required, required),
                reviewer,
                legacy,
                successor_active: false,
                projection_fresh: false,
                noticed_turn: None,
                observed_notice: None,
                review_reply: false,
                reconcile_reply: None,
                reconciled_review: None,
                review_open: review == 0,
                review_unknown: review == 1,
                review_opened: review != 2,
                queued: true,
                revision: 0,
                local_recorded: false,
                local_cached: false,
                daemon_up: true,
                worker_up: true,
                query_reply: None,
                observed_revision: None,
                observed_queue: false,
                observed_review: false,
                recovery_waits: false,
                judged: false,
                judged_during_queue: false,
                judged_during_review: false,
                judged_during_observed_review: false,
                local_result_needs_cache: false,
                local_reply: false,
                attempted_local: false,
                accepted_during_review: false,
                attempted_finish: false,
                local_reported_while_blocked: false,
            })
            .collect()
    }
    fn actions(&self, s: &State, out: &mut Vec<Action>) {
        if s.daemon_up && s.faults.available(Fault::DaemonCrash) {
            out.push(Action::CrashDaemon);
        }
        if !s.daemon_up {
            out.push(Action::RestartDaemon);
        }
        if s.worker_up && s.faults.available(Fault::WorkerCrash) {
            out.push(Action::CrashWorker);
        }
        if !s.worker_up {
            out.push(Action::RestartWorker);
        }
        if s.daemon_up
            && s.worker_up
            && s.query_reply.is_none()
            && s.observed_revision != Some(s.revision)
        {
            out.push(Action::QueryWorker);
        }
        if s.daemon_up && s.query_reply.is_some() {
            out.push(Action::QueryReply);
            if s.faults.available(Fault::Query) {
                out.push(Action::LoseQueryReply);
            }
        }
        if s.successor_active && !s.projection_fresh {
            out.push(Action::CatchUpView);
        }
        if s.successor_active && s.noticed_turn.is_none() {
            out.push(Action::NoticeSuccessor);
        }
        if s.review_open {
            out.push(Action::CloseReview);
        }
        if s.review_unknown {
            out.push(Action::ResolveUnknown);
        }
        if s.legacy && s.worker_up && !s.judged && !s.successor_active && !s.review_opened {
            out.push(Action::StartSuccessor);
        }
        // A legacy tool call needs a child turn; a person may start review directly.
        if s.daemon_up
            && !s.judged
            && !s.review_open
            && !s.review_unknown
            && !s.review_opened
            && ((s.legacy && s.successor_active) || !s.legacy)
            && !s.review_reply
        {
            out.push(Action::OpenReview);
        }
        if s.review_reply {
            out.push(Action::ReviewOpenReply);
            if s.faults.available(Fault::ReviewOpen) {
                out.push(Action::LoseReviewOpenReply);
            }
        }
        if s.queued {
            out.push(Action::ResolveQueue);
        }
        if s.daemon_up
            && s.observed_revision.is_some()
            && !s.judged
            && !s.recovery_waits
            && s.reconcile_reply.is_none()
            && s.reconciled_review.is_none()
        {
            out.push(Action::ReconcileQuery);
        }
        if s.daemon_up && s.reconcile_reply.is_some() {
            out.push(Action::ReconcileReply);
            if s.faults.available(Fault::ReconcileReview) {
                out.push(Action::LoseReconcileReply);
            }
        }
        if s.daemon_up
            && s.observed_revision.is_some()
            && !s.judged
            && (s.recovery_waits || s.reconciled_review.is_some())
        {
            out.push(Action::Judge);
        }
        if s.worker_up && !s.attempted_local && !s.local_result_needs_cache && !s.local_reply {
            out.push(Action::LocalHandback);
        }
        if s.worker_up && s.local_result_needs_cache {
            out.push(Action::CacheLocalResult);
        }
        if s.worker_up && s.local_reply {
            out.push(Action::LocalHandbackReply);
            if s.faults.available(Fault::LocalHandback) {
                out.push(Action::LoseLocalHandbackReply);
            }
        }
        if s.worker_up && !s.attempted_finish {
            out.push(Action::LocalFinish);
        }
    }
    fn next_state(&self, s: &State, action: Action) -> Option<State> {
        if !self.enabled_action(&action) {
            return None;
        }
        let mut n = s.clone();
        match action {
            Action::CrashDaemon => {
                n.daemon_up = false;
                n.query_reply = None;
                n.observed_revision = None;
                n.observed_queue = false;
                n.observed_review = false;
                n.recovery_waits = false;
                n.observed_notice = None;
                n.reconcile_reply = None;
                n.reconciled_review = None;
                n.review_reply = false;
                n.judged = false;
                n.faults.fire(Fault::DaemonCrash);
            }
            Action::RestartDaemon => n.daemon_up = true,
            Action::CrashWorker => {
                n.worker_up = false;
                n.local_result_needs_cache = false;
                n.local_reply = false;
                n.review_reply = false;
                n.faults.fire(Fault::WorkerCrash);
            }
            Action::RestartWorker => n.worker_up = true,
            Action::QueryWorker => {
                n.query_reply = Some((
                    s.revision,
                    s.review_open || s.review_unknown,
                    s.queued,
                    s.noticed_turn,
                ))
            }
            Action::QueryReply => {
                let (revision, review, queued, noticed_turn) = s.query_reply?;
                let queue = queued
                    && self.mutant != Mutant::IgnoreQueue
                    && !(self.mutant == Mutant::ForgetQueuedOnCrash
                        && s.faults.fired(Fault::DaemonCrash));
                let image = ChildFinishImage {
                    completed_ordinal: 1,
                    noticed_turn,
                    review_open: review && self.mutant != Mutant::IgnoreReview,
                    handback_queued: queue,
                    ..Default::default()
                };
                n.recovery_waits = recover(&image)
                    .iter()
                    .any(|effect| matches!(effect, ChildEffect::Wait(_)));
                n.query_reply = None;
                n.observed_revision = Some(revision);
                n.observed_notice = noticed_turn;
                n.observed_queue = queue;
                n.observed_review = review;
            }
            Action::LoseQueryReply => {
                n.query_reply = None;
                n.faults.fire(Fault::Query);
            }
            Action::CloseReview => {
                n.review_open = false;
                n.revision += 1;
            }
            Action::ResolveUnknown => {
                n.review_unknown = false;
                n.revision += 1;
            }
            Action::StartSuccessor => n.successor_active = true,
            Action::CatchUpView => n.projection_fresh = true,
            Action::NoticeSuccessor => n.noticed_turn = Some(2),
            Action::OpenReview => {
                n.review_reply = true;
                n.review_open = true;
                n.review_opened = true;
                n.revision += 1;
            }
            Action::ReviewOpenReply => n.review_reply = false,
            Action::LoseReviewOpenReply => {
                n.review_reply = false;
                n.faults.fire(Fault::ReviewOpen);
            }
            Action::ReconcileQuery => {
                let newest = if s.successor_active && s.projection_fresh {
                    2
                } else {
                    1
                };
                let finished = super::projection_model::view_has_finished(newest, 1);
                n.reconcile_reply = Some((s.review_open || s.review_unknown, finished));
            }
            Action::ReconcileReply => {
                n.reconciled_review = s.reconcile_reply;
                n.reconcile_reply = None;
            }
            Action::LoseReconcileReply => {
                n.reconcile_reply = None;
                n.faults.fire(Fault::ReconcileReview);
            }
            Action::ResolveQueue => {
                n.queued = false;
                n.revision += 1;
            }
            Action::Judge => {
                let obsolete = settle_child_step(&ChildFinishImage {
                    completed_ordinal: 1,
                    noticed_turn: s.observed_notice,
                    ..Default::default()
                })
                .contains(&ChildEffect::Settled);
                let blocked = if s.reviewer {
                    reviewer_waits_for_handback(
                        false,
                        s.observed_queue && self.mutant != Mutant::ReviewerIgnoresQueue,
                    )
                } else {
                    s.recovery_waits
                };
                if blocked || self.mutant == Mutant::JudgeStalls {
                    return None;
                }
                // The reconciliation re-reads review and can also see a newer
                // active turn. Its production decision treats either as settled.
                let (review, finished) = if s.reviewer {
                    (false, true)
                } else {
                    s.reconciled_review?
                };
                let report = if review {
                    ReportFact::NotNews
                } else {
                    match finish_disposition(finished, finished, false) {
                        FinishDisposition::NotFinished => ReportFact::NotFinished {
                            newer_or_active: s.successor_active,
                        },
                        FinishDisposition::Reported => ReportFact::Told,
                        FinishDisposition::Ready => {
                            unreachable!("scenario starts with its finish marker")
                        }
                    }
                };
                let effect = settle_child_step(&ChildFinishImage {
                    report_fact: Some(report),
                    parent_wait: Some(false),
                    ..Default::default()
                });
                n.judged = true;
                let acted = !obsolete && effect.contains(&ChildEffect::Park);
                n.judged_during_queue |= !obsolete && s.queued;
                n.judged_during_review |=
                    acted && !s.reviewer && (s.review_open || s.review_unknown);
                n.judged_during_observed_review |= !obsolete && !s.reviewer && s.observed_review;
            }
            Action::LocalFinish => {
                n.attempted_finish = true;
                let facts = LocalTurnFacts {
                    busy: false,
                    review_open: (s.review_open || s.review_unknown)
                        && self.mutant != Mutant::FinishIgnoresReview,
                    unfinished: false,
                    handback_required: false,
                    has_handback: false,
                    resumed_message: false,
                    empty_mailbox_wake: false,
                };
                n.local_reported_while_blocked = (s.review_open || s.review_unknown)
                    && matches!(local_finish_decision(&facts), LocalFinish::Report { .. });
            }
            Action::LocalHandback => {
                if s.local_cached {
                    n.local_reply = true;
                    return Some(n);
                }
                let mut snapshot = RelaySnapshot::new("child".into());
                let request = SubagentHandback {
                    command_id: "turn".into(),
                    message: "answer".into(),
                    recorded_at_ms: 0,
                };
                if s.local_recorded {
                    snapshot.recorded_handbacks.push(request.clone());
                }
                let decision = record_local_handback(
                    &snapshot,
                    &request,
                    (s.review_open || s.review_unknown)
                        && self.mutant != Mutant::LocalIgnoresReview,
                );
                n.accepted_during_review |= (s.review_open || s.review_unknown)
                    && decision.admission == HandbackAdmission::Record;
                if decision.admission == HandbackAdmission::Record {
                    n.local_recorded = true;
                }
                n.local_result_needs_cache = true;
            }
            Action::CacheLocalResult => {
                n.local_result_needs_cache = false;
                n.local_cached = true;
                n.local_reply = true;
            }
            Action::LocalHandbackReply => {
                n.local_reply = false;
                n.attempted_local = true;
            }
            Action::LoseLocalHandbackReply => {
                n.local_reply = false;
                n.faults.fire(Fault::LocalHandback);
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        let mut props = vec![
            Property::always("queue_owns_handback", |_, s: &State| !s.judged_during_queue),
            Property::always("review_holds_plain_child", |_, s: &State| {
                !s.judged_during_observed_review
            }),
            Property::always("review_refuses_local_handback", |_, s: &State| {
                !s.accepted_during_review
            }),
            Property::always("local_finish_defers_to_review", |_, s: &State| {
                !s.local_reported_while_blocked
            }),
            Property::always("gate_settled", |m, s: &State| {
                !crate::model_check::is_terminal(m, s) || s.judged
            }),
        ];
        if self.local {
            props.retain(|p| {
                matches!(
                    p.name,
                    "review_refuses_local_handback" | "local_finish_defers_to_review"
                )
            });
        } else {
            props.retain(|p| {
                !matches!(
                    p.name,
                    "review_refuses_local_handback" | "local_finish_defers_to_review"
                )
            });
        }
        if self.inspect_stale_review {
            props.push(Property::always(
                "review_holds_current_child",
                |_, s: &State| !s.judged_during_review,
            ));
            props.push(Property::always(
                "review_holds_person_child",
                |_, s: &State| !(!s.legacy && s.judged_during_review),
            ));
            props.push(Property::always(
                "review_holds_legacy_child",
                |_, s: &State| !(s.legacy && s.successor_active && s.judged_during_review),
            ));
        }
        for action in Action::all().iter().filter(|a| self.enabled_action(a)) {
            for fault in action.required_faults() {
                props.push(match fault {
                    Fault::DaemonCrash => {
                        Property::sometimes("daemon_crash_reachable", |_, s: &State| {
                            s.faults.fired(Fault::DaemonCrash)
                        })
                    }
                    Fault::WorkerCrash => {
                        Property::sometimes("worker_crash_reachable", |_, s: &State| {
                            s.faults.fired(Fault::WorkerCrash)
                        })
                    }
                    Fault::Query => {
                        Property::sometimes("query_reply_loss_reachable", |_, s: &State| {
                            s.faults.fired(Fault::Query)
                        })
                    }
                    Fault::ReviewOpen => {
                        Property::sometimes("review_open_reply_loss_reachable", |_, s: &State| {
                            s.faults.fired(Fault::ReviewOpen)
                        })
                    }
                    Fault::ReconcileReview => Property::sometimes(
                        "reconcile_review_reply_loss_reachable",
                        |_, s: &State| s.faults.fired(Fault::ReconcileReview),
                    ),
                    Fault::LocalHandback => {
                        Property::sometimes("handback_reply_loss_reachable", |_, s: &State| {
                            s.faults.fired(Fault::LocalHandback)
                        })
                    }
                    _ => unreachable!("fault is not used in gate scenario"),
                });
            }
        }
        props
    }
}
#[test]
fn review_and_handback_queue_properties() {
    let started = std::time::Instant::now();
    let model = GateModel {
        inspect_stale_review: false,
        local: false,
        mutant: Mutant::None,
    };
    crate::model_check::assert_acyclic(&model);
    let checker = model.checker().spawn_bfs().join();
    println!(
        "model_metrics states={} unique={} elapsed={:?}",
        checker.state_count(),
        checker.unique_state_count(),
        started.elapsed()
    );
    checker.assert_properties();
}
macro_rules! gate_mutant {
    ($name:ident, $mutant:ident, $property:literal) => {
        #[test]
        fn $name() {
            let model = GateModel {
                inspect_stale_review: false,
                local: matches!(
                    Mutant::$mutant,
                    Mutant::LocalIgnoresReview | Mutant::FinishIgnoresReview
                ),
                mutant: Mutant::$mutant,
            };
            let mut names = std::collections::BTreeSet::from([$property]);
            for p in model.properties() {
                if p.expectation == stateright::Expectation::Sometimes {
                    names.insert(p.name);
                }
            }
            let checker = model
                .checker()
                .finish_when(stateright::HasDiscoveries::AllOf(names.clone()))
                .spawn_bfs()
                .join();
            println!(
                "model_metrics states={} unique={}",
                checker.state_count(),
                checker.unique_state_count()
            );
            for name in names {
                println!("{:?}", checker.assert_any_discovery(name));
            }
        }
    };
}
gate_mutant!(
    open_review_is_judged_mutant,
    IgnoreReview,
    "review_holds_plain_child"
);
gate_mutant!(
    queued_handback_is_judged_mutant,
    IgnoreQueue,
    "queue_owns_handback"
);
gate_mutant!(
    reviewer_queued_handback_is_judged_mutant,
    ReviewerIgnoresQueue,
    "queue_owns_handback"
);
gate_mutant!(
    local_handback_ignores_review_mutant,
    LocalIgnoresReview,
    "review_refuses_local_handback"
);
gate_mutant!(
    local_finish_ignores_review_mutant,
    FinishIgnoresReview,
    "local_finish_defers_to_review"
);
gate_mutant!(
    daemon_restart_forgets_queued_handback_mutant,
    ForgetQueuedOnCrash,
    "queue_owns_handback"
);
gate_mutant!(judge_stalls_mutant, JudgeStalls, "gate_settled");

// Conditional known defect (#1820): a person's StartReview can open a review
// after the completion's and reconciliation's closed-review reads.
#[test]
fn stale_review_observation_after_person_opens_review() {
    let model = GateModel {
        mutant: Mutant::None,
        inspect_stale_review: true,
        local: false,
    };
    let mut names = std::collections::BTreeSet::from(["review_holds_person_child"]);
    for property in model.properties() {
        if property.expectation == stateright::Expectation::Sometimes {
            names.insert(property.name);
        }
    }
    let checker = model
        .checker()
        .finish_when(stateright::HasDiscoveries::AllOf(names.clone()))
        .spawn_bfs()
        .join();
    println!(
        "model_metrics states={} unique={}",
        checker.state_count(),
        checker.unique_state_count()
    );
    for name in names {
        println!("{:?}", checker.assert_any_discovery(name));
    }
}

#[test]
fn local_review_admission_properties() {
    let model = GateModel {
        mutant: Mutant::None,
        inspect_stale_review: false,
        local: true,
    };
    let started = std::time::Instant::now();
    crate::model_check::assert_acyclic(&model);
    let checker = model.checker().spawn_bfs().join();
    println!(
        "model_metrics states={} unique={} elapsed={:?}",
        checker.state_count(),
        checker.unique_state_count(),
        started.elapsed()
    );
    checker.assert_properties();
}

// Conditional known defect (#1820): a legacy child opens a review in its
// successor turn while the noticed snapshot and projection still lag.
#[test]
fn stale_review_observation_after_legacy_successor_starts() {
    let model = GateModel {
        mutant: Mutant::None,
        inspect_stale_review: true,
        local: false,
    };
    let mut names = std::collections::BTreeSet::from(["review_holds_legacy_child"]);
    for p in model.properties() {
        if p.expectation == stateright::Expectation::Sometimes {
            names.insert(p.name);
        }
    }
    let checker = model
        .checker()
        .finish_when(stateright::HasDiscoveries::AllOf(names.clone()))
        .spawn_bfs()
        .join();
    println!(
        "model_metrics states={} unique={}",
        checker.state_count(),
        checker.unique_state_count()
    );
    for name in names {
        println!("{:?}", checker.assert_any_discovery(name));
    }
}
