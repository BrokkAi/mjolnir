//! Handback recording and quota retry withdrawal share one journal transition.
use super::*;
use crate::activity::verdict::CompletionEvidence;
use crate::assessment::TurnAssessment;
use crate::continuation::{GeneratedPrompt, QuotaRecovery};
use crate::relay::{QueuedRelayPrompt, RelaySnapshot};
use crate::subagent::SubagentHandback;
use stateright::{Checker, Model, Property};
use std::sync::Arc;

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct State {
    recorded: bool,
    retry_queued: bool,
    deadline_armed: bool,
    crashed: bool,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum Action {
    Handback,
    Crash,
}
#[derive(Clone, Copy, PartialEq, Eq)]
enum Mutant {
    None,
    LeaveQueuedRetry,
    LeaveRetryDeadline,
}
struct QuotaModel {
    mutant: Mutant,
}
impl Model for QuotaModel {
    type State = State;
    type Action = Action;
    fn init_states(&self) -> Vec<State> {
        vec![State {
            recorded: false,
            retry_queued: true,
            deadline_armed: true,
            crashed: false,
        }]
    }
    fn actions(&self, s: &State, out: &mut Vec<Action>) {
        if !s.recorded {
            out.push(Action::Handback);
        }
        if !s.crashed {
            out.push(Action::Crash);
        }
    }
    fn next_state(&self, s: &State, action: Action) -> Option<State> {
        let mut n = s.clone();
        match action {
            Action::Crash => n.crashed = true,
            Action::Handback => {
                let mut snapshot = RelaySnapshot::new("child".into());
                snapshot.assessment = Some(Arc::new(TurnAssessment::pending(
                    "turn".into(),
                    7,
                    0,
                    CompletionEvidence {
                        stop_reason: "QuotaLimit".into(),
                        diagnostic: None,
                    },
                )));
                snapshot.continuation.quota_recovery = Some(QuotaRecovery {
                    user_command_id: "turn".into(),
                    completed_command_id: "turn".into(),
                    profile_id: "p".into(),
                    reset_at_ms: Some(2),
                    retry_at_ms: s.deadline_armed.then_some(1),
                    notice: String::new(),
                    submitted: false,
                });
                if s.retry_queued {
                    snapshot.queued_prompts.push(QueuedRelayPrompt {
                        command_id: GeneratedPrompt::QuotaRetry.command_id(7),
                        created_at_ms: 0,
                    });
                }
                let handback = SubagentHandback {
                    command_id: "turn".into(),
                    message: "done".into(),
                    recorded_at_ms: 0,
                };
                let decision = record_local_handback(&snapshot, &handback, false);
                if decision.admission == HandbackAdmission::Record {
                    n.recorded = true;
                }
                if decision.clear_quota && self.mutant != Mutant::LeaveRetryDeadline {
                    n.deadline_armed = false;
                }
                if !decision.withdraw.is_empty() && self.mutant != Mutant::LeaveQueuedRetry {
                    n.retry_queued = false;
                }
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        vec![
            Property::always("handback_withdraws_quota_retry", |_, s: &State| {
                !s.recorded || (!s.retry_queued && !s.deadline_armed)
            }),
            Property::always("quota_settles", |m, s: &State| {
                !crate::model_check::is_terminal(m, s) || s.recorded
            }),
        ]
    }
}
#[test]
fn handback_quota_settlement_properties() {
    let started = std::time::Instant::now();
    let model = QuotaModel {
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
macro_rules! quota_mutant {
    ($name:ident, $mutant:ident) => {
        #[test]
        fn $name() {
            let started = std::time::Instant::now();
            let checker = QuotaModel {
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
            println!(
                "{:?}",
                checker.assert_any_discovery("handback_withdraws_quota_retry")
            );
        }
    };
}
quota_mutant!(handback_keeps_queued_quota_retry_mutant, LeaveQueuedRetry);
quota_mutant!(handback_keeps_quota_deadline_mutant, LeaveRetryDeadline);
