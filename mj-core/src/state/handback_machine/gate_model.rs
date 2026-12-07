//! Queue ownership and review admission around a child's ended turn.
use super::*;
use crate::relay::RelaySnapshot;
use crate::subagent::SubagentHandback;
use stateright::{Checker, Model, Property};

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct State {
    reviewer: bool,
    review_open: bool,
    review_unknown: bool,
    review_opened: bool,
    queued: bool,
    judged: bool,
    attempted_local: bool,
    accepted_during_review: bool,
    attempted_finish: bool,
    local_reported_while_blocked: bool,
    crashed: bool,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum Action {
    CloseReview,
    ResolveUnknown,
    OpenReview,
    ResolveQueue,
    Judge,
    LocalHandback,
    LocalFinish,
    Crash,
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
}
impl Model for GateModel {
    type State = State;
    type Action = Action;
    fn init_states(&self) -> Vec<State> {
        [false, true]
            .into_iter()
            .flat_map(|reviewer| (0..3).map(move |review| (reviewer, review)))
            .map(|(reviewer, review)| State {
                reviewer,
                review_open: review == 0,
                review_unknown: review == 1,
                review_opened: review != 2,
                queued: true,
                judged: false,
                attempted_local: false,
                accepted_during_review: false,
                attempted_finish: false,
                local_reported_while_blocked: false,
                crashed: false,
            })
            .collect()
    }
    fn actions(&self, s: &State, out: &mut Vec<Action>) {
        if !s.crashed {
            out.push(Action::Crash);
        }
        if s.review_open {
            out.push(Action::CloseReview);
        }
        if s.review_unknown {
            out.push(Action::ResolveUnknown);
        }
        if !s.judged && !s.review_open && !s.review_unknown && !s.review_opened {
            out.push(Action::OpenReview);
        }
        if s.queued {
            out.push(Action::ResolveQueue);
        }
        if !s.attempted_local {
            out.push(Action::LocalHandback);
        }
        if !s.attempted_finish {
            out.push(Action::LocalFinish);
        }
        if !s.judged {
            out.push(Action::Judge);
        }
    }
    fn next_state(&self, s: &State, action: Action) -> Option<State> {
        let mut n = s.clone();
        match action {
            Action::Crash => {
                n.crashed = true;
                if s.queued && self.mutant == Mutant::ForgetQueuedOnCrash {
                    n.judged = true;
                }
            }
            Action::CloseReview => n.review_open = false,
            Action::ResolveUnknown => n.review_unknown = false,
            Action::OpenReview => {
                n.review_open = true;
                n.review_opened = true;
            }
            Action::ResolveQueue => n.queued = false,
            Action::Judge => {
                let blocked = if s.reviewer {
                    reviewer_waits_for_handback(
                        false,
                        s.queued && self.mutant != Mutant::ReviewerIgnoresQueue,
                    )
                } else {
                    let image = ChildFinishImage {
                        completed_ordinal: 1,
                        review_open: (s.review_open || s.review_unknown)
                            && self.mutant != Mutant::IgnoreReview,
                        handback_queued: s.queued && self.mutant != Mutant::IgnoreQueue,
                        ..Default::default()
                    };
                    settle_child_step(&image)
                        .iter()
                        .any(|effect| matches!(effect, ChildEffect::Wait(_)))
                };
                if blocked || self.mutant == Mutant::JudgeStalls {
                    return None;
                }
                n.judged = true;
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
                n.attempted_local = true;
                let snapshot = RelaySnapshot::new("child".into());
                let request = SubagentHandback {
                    command_id: "turn".into(),
                    message: "answer".into(),
                    recorded_at_ms: 0,
                };
                let decision = record_local_handback(
                    &snapshot,
                    &request,
                    (s.review_open || s.review_unknown)
                        && self.mutant != Mutant::LocalIgnoresReview,
                );
                n.accepted_during_review = (s.review_open || s.review_unknown)
                    && decision.admission == HandbackAdmission::Record;
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        vec![
            Property::always("queue_owns_handback", |_, s: &State| !s.judged || !s.queued),
            Property::always("review_holds_plain_child", |_, s: &State| {
                s.reviewer || !s.judged || (!s.review_open && !s.review_unknown)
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
        ]
    }
}
#[test]
fn review_and_handback_queue_properties() {
    let started = std::time::Instant::now();
    let model = GateModel {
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
    println!(
        "{} states ({} unique)",
        checker.state_count(),
        checker.unique_state_count()
    );
    checker.assert_properties();
}
macro_rules! gate_mutant {
    ($name:ident, $mutant:ident, $property:literal) => {
        #[test]
        fn $name() {
            let started = std::time::Instant::now();
            let checker = GateModel {
                mutant: Mutant::$mutant,
            }
            .checker()
            .spawn_bfs()
            .join();
            println!(
                "model_metrics states={} unique={} elapsed={:?}",
                checker.state_count(),
                checker.unique_state_count(),
                started.elapsed()
            );
            println!("{:?}", checker.assert_any_discovery($property));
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
