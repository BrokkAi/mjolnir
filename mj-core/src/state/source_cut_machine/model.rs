//! Bounded source-cut faults; each external effect is a separate action.
use super::*;
use stateright::{Checker, Model, Property};

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Mutant {
    None,
    // #1758(1): final-sync slot released before the generation pin.
    ReleaseSlot,
    // #1758(2): quota quiescence ignores the barrier cut.
    UncheckedStop,
    // cac165fda: stop independent children before verifying the parent.
    ChildrenEarly,
    // b93d4ca74 / 458ce2a66: publication alone authorizes cleanup.
    UnverifiedCleanup,
    // 69a636967: recovery ignores durable rollback intent.
    IgnoreRollback,
    // 77cc93e54: an unpublished capture is available for recovery.
    Unpublished,
    // Remove the store's compare-and-set on the current generation.
    StalePin,
    IgnoreSuspendPending,
    IgnoreDeferredStop,
    IgnoreUnrequestedQuotaStop,
    RestoreWithOpenBarrier,
    RestoreWithRecordedStop,
    FailWhenStopRecordedWithUnconfirmedBarrier,
    RefuseDeadCancelled,
    RequireRequestForReceipt,
    IgnoreReceiptError,
}
#[derive(Debug, Clone, Copy, Hash, PartialEq, Eq)]
enum Phase {
    Barrier,
    Stop,
    Receipt,
    Capture,
    Sync,
    Pin,
    Verify,
    Children,
    Seal,
    Rollback,
    Recover,
    RecoverStop,
    RecoveryRefused,
    RestoredRunning,
    Done,
    Recoverable,
}
#[derive(Debug, Clone, Hash, PartialEq, Eq)]
struct State {
    phase: Phase,
    quota: bool,
    cut: bool,
    work: bool,
    source: bool,
    relay_connected: bool,
    request_recorded: bool,
    receipt: bool,
    receipt_error: bool,
    bad_receipt_recovery: bool,
    barrier_open: bool,
    checkpoint_only: bool,
    sync_slot: bool,
    published: bool,
    current: u8,
    final_gen: u8,
    pinned: bool,
    verified: bool,
    rollback: bool,
    children: bool,
    destroyed: bool,
    bad_stop: bool,
    unconfirmed_stop: bool,
    crash_used: bool,
    cancel_used: bool,
    publish_used: bool,
    work_used: bool,
    loss_used: bool,
}
#[derive(Debug, Clone, PartialEq)]
enum Action {
    Advance,
    CaptureFailed,
    VerifyFailed,
    Crash,
    Cancel,
    Publish,
    Work,
    LoseSource,
    StopUnconfirmed,
    StopRejected,
    StopUnrequested,
    CloseBarrier,
    LateStop,
    StartCheckpointOnly,
    CancelRecovery,
    DisconnectRelay,
    ForgetRequest,
    ErrorReceipt,
}
struct Cut(Mutant);
impl Cut {
    fn outcome(&self, stage: Stage, succeeded: bool) -> Effect {
        match (self.0, stage, succeeded) {
            (Mutant::ChildrenEarly, Stage::Capture, true) => Effect::StopChildren,
            (Mutant::UnverifiedCleanup, Stage::Capture, true) => Effect::Seal,
            (Mutant::Unpublished, Stage::Capture, false) => Effect::Pin,
            _ => after(stage, succeeded),
        }
    }
}
impl Model for Cut {
    type State = State;
    type Action = Action;
    fn init_states(&self) -> Vec<State> {
        [false, true]
            .into_iter()
            .map(|quota| State {
                phase: Phase::Barrier,
                quota,
                cut: false,
                work: false,
                source: true,
                relay_connected: true,
                request_recorded: false,
                receipt: false,
                receipt_error: false,
                bad_receipt_recovery: false,
                barrier_open: false,
                checkpoint_only: false,
                sync_slot: false,
                published: false,
                current: 0,
                final_gen: 0,
                pinned: false,
                verified: false,
                rollback: false,
                children: false,
                destroyed: false,
                bad_stop: false,
                unconfirmed_stop: false,
                crash_used: false,
                cancel_used: false,
                publish_used: false,
                work_used: false,
                loss_used: false,
            })
            .collect()
    }
    fn actions(&self, s: &State, a: &mut Vec<Action>) {
        if matches!(
            s.phase,
            Phase::Done | Phase::Recoverable | Phase::RecoveryRefused | Phase::RestoredRunning
        ) {
            return;
        }
        a.push(Action::Advance);
        if s.phase == Phase::Recover && s.pinned && s.receipt {
            if s.request_recorded {
                a.push(Action::ForgetRequest);
            }
            if !s.receipt_error {
                a.push(Action::ErrorReceipt);
            }
        }
        if s.phase == Phase::RecoverStop && !s.checkpoint_only {
            a.push(Action::StartCheckpointOnly);
        }
        if s.phase == Phase::RecoverStop && !s.cancel_used {
            a.push(Action::CancelRecovery);
        }
        if s.phase == Phase::RecoverStop && s.relay_connected {
            a.push(Action::DisconnectRelay);
        }
        if s.phase == Phase::RecoverStop && s.barrier_open {
            a.push(Action::CloseBarrier);
            if !s.request_recorded && s.source && (!s.quota || s.cut) {
                a.push(Action::LateStop);
            }
        }
        if s.phase == Phase::Stop {
            a.push(Action::StopUnconfirmed);
            if s.quota {
                a.push(Action::StopRejected);
                a.push(Action::StopUnrequested);
            }
        }
        if s.phase == Phase::Sync {
            a.push(Action::CaptureFailed);
        }
        if s.phase == Phase::Verify {
            a.push(Action::VerifyFailed);
        }
        if !s.crash_used && s.phase != Phase::Recover {
            a.push(Action::Crash);
        }
        if !s.cancel_used && !s.rollback && !matches!(s.phase, Phase::Rollback | Phase::Recover) {
            a.push(Action::Cancel);
        }
        if !s.publish_used && !s.sync_slot && !s.pinned {
            a.push(Action::Publish);
        }
        if s.quota && !s.work_used && matches!(s.phase, Phase::Barrier | Phase::Stop) {
            a.push(Action::Work);
        }
        if !s.loss_used && s.source {
            a.push(Action::LoseSource);
        }
    }
    fn next_state(&self, s: &State, action: Action) -> Option<State> {
        let mut n = s.clone();
        match action {
            Action::ForgetRequest => n.request_recorded = false,
            Action::ErrorReceipt => n.receipt_error = true,
            Action::CancelRecovery => n.cancel_used = true,
            Action::DisconnectRelay => n.relay_connected = false,
            Action::StopUnconfirmed => {
                n.unconfirmed_stop = true;
                n.source = false;
                n.phase = match post_stop_error(
                    false,
                    self.0 != Mutant::IgnoreSuspendPending,
                    false,
                    false,
                    false,
                    PostStopWorkerMode::Absent,
                ) {
                    PostStopErrorDecision::ReturnError => Phase::Recoverable,
                    PostStopErrorDecision::AlreadyStopped => Phase::Capture,
                    _ => unreachable!(),
                };
            }
            Action::StopRejected | Action::StopUnrequested => {
                n.unconfirmed_stop = true;
                n.source = false;
                let deferred =
                    matches!(action, Action::StopRejected) && self.0 != Mutant::IgnoreDeferredStop;
                let quota_unrequested = matches!(action, Action::StopUnrequested)
                    && self.0 != Mutant::IgnoreUnrequestedQuotaStop;
                n.phase = match post_stop_error(
                    false,
                    false,
                    false,
                    deferred,
                    quota_unrequested,
                    PostStopWorkerMode::Absent,
                ) {
                    PostStopErrorDecision::RestartRefusedOriginDelta => {
                        n.rollback = true;
                        Phase::Rollback
                    }
                    PostStopErrorDecision::AlreadyStopped => Phase::Capture,
                    _ => unreachable!(),
                };
            }
            Action::StartCheckpointOnly => n.checkpoint_only = true,
            Action::CloseBarrier => n.barrier_open = false,
            Action::LateStop => n.request_recorded = true,
            Action::Publish => {
                n.publish_used = true;
                n.current += 1;
            }
            Action::Work => {
                n.work_used = true;
                n.work = true;
                n.cut = false;
            }
            Action::LoseSource => {
                n.loss_used = true;
                n.source = false;
            }
            Action::Cancel => {
                n.cancel_used = true;
                n.rollback = true;
                n.phase = Phase::Rollback;
            }
            Action::Crash => {
                n.crash_used = true;
                n.phase = if s.phase == Phase::Stop {
                    Phase::RecoverStop
                } else {
                    Phase::Recover
                };
                n.sync_slot = false;
            }
            Action::CaptureFailed => {
                if self.outcome(Stage::Capture, false) == Effect::Pin {
                    n.phase = Phase::Pin;
                    n.final_gen = n.current + 1;
                    n.sync_slot = true;
                } else if self.outcome(Stage::Capture, false) == Effect::Rollback {
                    n.rollback = true;
                    n.phase = Phase::Rollback;
                }
            }
            Action::VerifyFailed => {
                if after(Stage::Verify, false) == Effect::Rollback {
                    n.rollback = true;
                    n.phase = Phase::Rollback;
                }
            }
            Action::Advance => match s.phase {
                Phase::Barrier => {
                    if s.quota && s.work {
                        n.rollback = true;
                        n.phase = Phase::Rollback;
                    } else {
                        n.cut = true;
                        n.barrier_open = true;
                        n.phase = Phase::Stop;
                    }
                }
                Phase::Stop => {
                    if !s.source {
                        n.phase = Phase::Recoverable;
                    } else if s.quota
                        && matches!(
                            quiescence(
                                false,
                                if self.0 == Mutant::UncheckedStop || s.cut {
                                    None
                                } else {
                                    Some(())
                                }
                            ),
                            Quiescence::Refuse(())
                        )
                    {
                        n.rollback = true;
                        n.phase = Phase::Rollback;
                    } else {
                        n.bad_stop |= s.quota && !s.cut && s.work;
                        n.request_recorded = true;
                        n.phase = Phase::Receipt;
                    }
                }
                Phase::Receipt => {
                    if s.source {
                        n.receipt = true;
                        n.checkpoint_only = true;
                        n.phase = Phase::Capture;
                    } else {
                        n.phase = Phase::Recoverable;
                    }
                }
                Phase::Capture => {
                    if !s.source {
                        n.phase = Phase::Recoverable;
                    } else {
                        n.sync_slot = true;
                        n.phase = Phase::Sync;
                    }
                }
                Phase::Sync => {
                    if !s.source {
                        n.sync_slot = false;
                        n.phase = Phase::Recoverable;
                    } else {
                        n.current += 1;
                        n.final_gen = n.current;
                        n.published = true;
                        n.phase = match self.outcome(Stage::Capture, true) {
                            Effect::Pin => Phase::Pin,
                            Effect::StopChildren => Phase::Children,
                            Effect::Seal => Phase::Seal,
                            _ => unreachable!(),
                        };
                        if matches!(self.0, Mutant::ReleaseSlot | Mutant::StalePin) {
                            n.sync_slot = false;
                        }
                    }
                }
                Phase::Pin => {
                    if (!s.published || s.current != s.final_gen)
                        && !matches!(self.0, Mutant::Unpublished | Mutant::StalePin)
                    {
                        n.rollback = true;
                        n.phase = Phase::Rollback;
                    } else {
                        n.pinned = true;
                        n.phase = match after(Stage::Pin, true) {
                            Effect::Verify => Phase::Verify,
                            _ => unreachable!(),
                        };
                    }
                }
                Phase::Verify => {
                    n.verified = true;
                    n.phase = match after(Stage::Verify, true) {
                        Effect::StopChildren => Phase::Children,
                        _ => unreachable!(),
                    };
                }
                Phase::Children => {
                    n.children = true;
                    n.phase = match after(Stage::Children, true) {
                        Effect::Seal => Phase::Seal,
                        _ => unreachable!(),
                    };
                }
                Phase::Seal => {
                    let decision = if self.0 == Mutant::UnverifiedCleanup {
                        Cleanup::Teardown
                    } else {
                        cleanup(if s.verified { Ok(()) } else { Err(()) })
                    };
                    match decision {
                        Cleanup::Teardown => {
                            n.destroyed = true;
                            n.pinned = false;
                            n.sync_slot = false;
                            n.phase = Phase::Done;
                        }
                        Cleanup::Refuse(()) => {
                            n.rollback = true;
                            n.phase = Phase::Rollback;
                        }
                    }
                }
                Phase::Rollback => {
                    n.pinned = false;
                    n.sync_slot = false;
                    n.phase = Phase::Done;
                }
                Phase::Recover => {
                    let quiescent = recovery_quiescence(false, s.receipt)
                        && (self.0 != Mutant::RequireRequestForReceipt || s.request_recorded);
                    if matches!(
                        recovery(if self.0 == Mutant::IgnoreRollback {
                            None
                        } else {
                            (s.rollback
                                || (s.receipt_error && self.0 != Mutant::IgnoreReceiptError))
                                .then_some(())
                        }),
                        Recovery::Rollback(())
                    ) {
                        n.phase = Phase::Rollback;
                    } else if s.pinned && quiescent {
                        n.bad_receipt_recovery = s.receipt_error;
                        n.sync_slot = true;
                        n.phase = Phase::Verify;
                    } else if s.pinned || !s.source {
                        n.bad_receipt_recovery =
                            s.pinned && s.receipt && !s.request_recorded && !s.receipt_error;
                        n.phase = Phase::Recoverable;
                    } else if s.request_recorded && !quiescent {
                        n.phase = Phase::Receipt;
                    } else {
                        n.published = false;
                        n.phase = Phase::Barrier;
                    }
                }
                Phase::RecoverStop => {
                    let decision = if self.0 == Mutant::FailWhenStopRecordedWithUnconfirmedBarrier
                        && s.barrier_open
                    {
                        None
                    } else {
                        recover_unsealed_source_stop(
                            !s.barrier_open || self.0 == Mutant::RestoreWithOpenBarrier,
                            (s.request_recorded || s.receipt)
                                && self.0 != Mutant::RestoreWithRecordedStop,
                            s.checkpoint_only,
                            !s.source && !(self.0 == Mutant::RefuseDeadCancelled && s.cancel_used),
                        )
                    };
                    n.phase = match decision {
                        None => Phase::RecoveryRefused,
                        Some(SourceStopRecovery::RestoreRunning) => Phase::RestoredRunning,
                        Some(SourceStopRecovery::SettleAcceptedStop)
                            if s.request_recorded && !s.receipt =>
                        {
                            Phase::Receipt
                        }
                        Some(SourceStopRecovery::SettleAcceptedStop) => Phase::Recoverable,
                    };
                }
                Phase::Done
                | Phase::Recoverable
                | Phase::RecoveryRefused
                | Phase::RestoredRunning => unreachable!(),
            },
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        let all = vec![
            Property::always("dead cancelled stop settles", |_, s: &State| {
                s.phase != Phase::RecoveryRefused || s.source || !s.cancel_used
            }),
            Property::sometimes(
                "disconnected worker drains recorded stop",
                |_, s: &State| {
                    !s.relay_connected
                        && s.source
                        && s.request_recorded
                        && s.phase == Phase::Receipt
                },
            ),
            Property::always("recorded stop settles", |_, s: &State| {
                s.phase != Phase::RecoveryRefused || !(s.request_recorded || s.receipt)
            }),
            Property::sometimes("settle after unconfirmed closure", |_, s: &State| {
                s.phase == Phase::Receipt && s.crash_used && s.barrier_open && s.request_recorded
            }),
            Property::always("no restore while stopping", |_, s: &State| {
                s.phase != Phase::RestoredRunning
                    || (!s.barrier_open && !s.request_recorded && !s.receipt && !s.checkpoint_only)
            }),
            Property::always("unconfirmed stop cannot capture", |_, s: &State| {
                !s.unconfirmed_stop
                    || !matches!(
                        s.phase,
                        Phase::Capture
                            | Phase::Sync
                            | Phase::Pin
                            | Phase::Verify
                            | Phase::Children
                            | Phase::Seal
                    ) && !s.destroyed
            }),
            Property::always("receipt recovery", |_, s: &State| !s.bad_receipt_recovery),
            Property::always("continuous exclusion", |_, s: &State| {
                !matches!(
                    s.phase,
                    Phase::Sync | Phase::Pin | Phase::Verify | Phase::Children | Phase::Seal
                ) || s.sync_slot
            }),
            Property::always("quiescence cut", |_, s: &State| !s.bad_stop),
            Property::always("children after verification", |_, s: &State| {
                !s.children || s.verified
            }),
            Property::always("verified cleanup", |_, s: &State| {
                !s.destroyed || s.verified
            }),
            Property::always("rollback intent", |_, s: &State| {
                !(s.rollback && s.destroyed)
            }),
            Property::always("published capture", |_, s: &State| !s.pinned || s.published),
            Property::always("no stale generation accepted", |_, s: &State| {
                !s.pinned || s.current == s.final_gen
            }),
            Property::always("pin released", |_, s: &State| {
                s.phase != Phase::Done || !s.pinned
            }),
            Property::sometimes("checkpoint-only recovery", |_, s: &State| {
                s.phase == Phase::RecoverStop && s.checkpoint_only
            }),
            Property::sometimes("recovery before receipt", |_, s: &State| {
                s.phase == Phase::Recover && s.request_recorded && !s.receipt
            }),
            Property::always("settles", |m, s: &State| {
                !crate::model_check::is_terminal(m, s)
                    || matches!(
                        s.phase,
                        Phase::Done
                            | Phase::Recoverable
                            | Phase::RecoveryRefused
                            | Phase::RestoredRunning
                    )
            }),
        ];
        let target = match self.0 {
            Mutant::None => return all,
            Mutant::RequireRequestForReceipt | Mutant::IgnoreReceiptError => "receipt recovery",
            Mutant::RefuseDeadCancelled => "dead cancelled stop settles",
            Mutant::FailWhenStopRecordedWithUnconfirmedBarrier => "recorded stop settles",
            Mutant::RestoreWithOpenBarrier | Mutant::RestoreWithRecordedStop => {
                "no restore while stopping"
            }
            Mutant::ReleaseSlot => "continuous exclusion",
            Mutant::UncheckedStop => "quiescence cut",
            Mutant::ChildrenEarly => "children after verification",
            Mutant::UnverifiedCleanup => "verified cleanup",
            Mutant::IgnoreRollback => "rollback intent",
            Mutant::Unpublished => "published capture",
            Mutant::StalePin => "no stale generation accepted",
            Mutant::IgnoreSuspendPending => "unconfirmed stop cannot capture",
            Mutant::IgnoreDeferredStop | Mutant::IgnoreUnrequestedQuotaStop => {
                "unconfirmed stop cannot capture"
            }
        };
        all.into_iter().filter(|p| p.name == target).collect()
    }
}
#[test]
fn source_cut_machine_model() {
    let model = Cut(Mutant::None);
    crate::model_check::assert_acyclic(&model);
    let checker = model.checker().spawn_bfs().join();
    checker.assert_properties();
    println!(
        "states: {} total, {} unique",
        checker.state_count(),
        checker.unique_state_count()
    );
}
#[test]
fn source_cut_machine_mutants() {
    for (mutant, property) in [
        (Mutant::RequireRequestForReceipt, "receipt recovery"),
        (Mutant::IgnoreReceiptError, "receipt recovery"),
        (Mutant::RefuseDeadCancelled, "dead cancelled stop settles"),
        (
            Mutant::FailWhenStopRecordedWithUnconfirmedBarrier,
            "recorded stop settles",
        ),
        (Mutant::RestoreWithOpenBarrier, "no restore while stopping"),
        (Mutant::RestoreWithRecordedStop, "no restore while stopping"),
        (Mutant::ReleaseSlot, "continuous exclusion"),
        (Mutant::UncheckedStop, "quiescence cut"),
        (Mutant::ChildrenEarly, "children after verification"),
        (Mutant::UnverifiedCleanup, "verified cleanup"),
        (Mutant::IgnoreRollback, "rollback intent"),
        (Mutant::Unpublished, "published capture"),
        (Mutant::StalePin, "no stale generation accepted"),
        (
            Mutant::IgnoreSuspendPending,
            "unconfirmed stop cannot capture",
        ),
        (
            Mutant::IgnoreDeferredStop,
            "unconfirmed stop cannot capture",
        ),
        (
            Mutant::IgnoreUnrequestedQuotaStop,
            "unconfirmed stop cannot capture",
        ),
    ] {
        let checker = Cut(mutant).checker().spawn_bfs().join();
        println!(
            "{mutant:?}: {:?}",
            checker.assert_any_discovery(property).into_actions()
        );
    }
}

#[derive(Debug, Clone, Copy, Hash, PartialEq, Eq)]
enum ReconcilePhase {
    FailedStop,
    Pending,
    Restart,
    Running,
    RunningAfterCrash,
    Continued,
    Terminal,
}
#[derive(Debug, Clone, Hash, PartialEq, Eq)]
struct ReconcileState {
    phase: ReconcilePhase,
    recorded: bool,
    worker_dead: bool,
    cancelled: bool,
    handoff: bool,
    error: bool,
    restored: bool,
}
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum ReconcileMutant {
    None,
    TerminalBeforeReconcile,
    ContinueAfterFailure,
    ResumeFailedAfterCrash,
}
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum ReconcileAction {
    Advance,
    Crash,
}
struct ReconcileModel(ReconcileMutant);
impl Model for ReconcileModel {
    type State = ReconcileState;
    type Action = ReconcileAction;
    fn init_states(&self) -> Vec<Self::State> {
        let mut states = Vec::new();
        for recorded in [false, true] {
            for cancelled in [false, true] {
                for handoff in [false, true] {
                    for worker_dead in [false, true] {
                        states.push(ReconcileState {
                            phase: ReconcilePhase::FailedStop,
                            recorded,
                            worker_dead,
                            cancelled,
                            handoff,
                            error: false,
                            restored: false,
                        });
                    }
                }
            }
        }
        states
    }
    fn actions(&self, s: &Self::State, actions: &mut Vec<Self::Action>) {
        if !matches!(
            s.phase,
            ReconcilePhase::Continued | ReconcilePhase::Terminal
        ) {
            actions.push(ReconcileAction::Advance);
            if s.phase == ReconcilePhase::Running {
                actions.push(ReconcileAction::Crash);
            }
        }
    }
    fn next_state(&self, s: &Self::State, action: Self::Action) -> Option<Self::State> {
        let mut n = s.clone();
        if action == ReconcileAction::Crash {
            n.phase = ReconcilePhase::RunningAfterCrash;
            return Some(n);
        }
        n.phase = match s.phase {
            ReconcilePhase::FailedStop => {
                let awaiting = move_awaits_source_stop_reconciliation(
                    false,
                    MovePhase::Capturing,
                    false,
                    SessionState::Closing,
                    false,
                    false,
                    false,
                );
                match failed_source_cut_outcome(
                    s.handoff,
                    awaiting && self.0 != ReconcileMutant::TerminalBeforeReconcile,
                ) {
                    FailedSourceCutOutcome::HandoffInterrupted => ReconcilePhase::Pending,
                    FailedSourceCutOutcome::AwaitStopReconciliation => {
                        n.error = true;
                        ReconcilePhase::Pending
                    }
                    FailedSourceCutOutcome::PublishTerminal => ReconcilePhase::Terminal,
                }
            }
            ReconcilePhase::Pending => {
                match recover_unsealed_source_stop(!s.worker_dead, s.recorded, false, s.worker_dead)
                {
                    Some(SourceStopRecovery::SettleAcceptedStop) => ReconcilePhase::Restart,
                    Some(SourceStopRecovery::RestoreRunning) => {
                        n.restored = true;
                        ReconcilePhase::Running
                    }
                    None => {
                        unreachable!("the model either closes the barrier or proves worker exit")
                    }
                }
            }
            ReconcilePhase::Restart => {
                n.restored = true;
                ReconcilePhase::Running
            }
            ReconcilePhase::Running | ReconcilePhase::RunningAfterCrash => {
                let cancel = s.cancelled && self.0 != ReconcileMutant::ContinueAfterFailure;
                let error = s.error
                    && self.0 != ReconcileMutant::ContinueAfterFailure
                    && !(self.0 == ReconcileMutant::ResumeFailedAfterCrash
                        && s.phase == ReconcilePhase::RunningAfterCrash);
                match after_reconciled_source_stop(true, cancel, error) {
                    ReconciledSourceStopAction::ContinueMove => ReconcilePhase::Continued,
                    ReconciledSourceStopAction::PublishFailure => ReconcilePhase::Terminal,
                }
            }
            _ => return None,
        };
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        let properties = vec![
            Property::sometimes("dead cancelled stop restarts", |_, s: &ReconcileState| {
                s.phase == ReconcilePhase::Restart && s.worker_dead && s.cancelled && !s.recorded
            }),
            Property::sometimes("dead cancelled stop resolves", |_, s: &ReconcileState| {
                s.phase == ReconcilePhase::Terminal && s.worker_dead && s.cancelled && s.restored
            }),
            Property::always(
                "terminal only after source restored",
                |_, s: &ReconcileState| s.phase != ReconcilePhase::Terminal || s.restored,
            ),
            Property::always("failure does not resume move", |_, s: &ReconcileState| {
                s.phase != ReconcilePhase::Continued || (!s.error && !s.cancelled)
            }),
            Property::always("settles", |m, s: &ReconcileState| {
                !crate::model_check::is_terminal(m, s)
                    || matches!(
                        s.phase,
                        ReconcilePhase::Terminal | ReconcilePhase::Continued
                    )
            }),
        ];
        match self.0 {
            ReconcileMutant::None => properties,
            ReconcileMutant::TerminalBeforeReconcile => properties
                .into_iter()
                .filter(|p| p.name == "terminal only after source restored")
                .collect(),
            ReconcileMutant::ContinueAfterFailure | ReconcileMutant::ResumeFailedAfterCrash => {
                properties
                    .into_iter()
                    .filter(|p| p.name == "failure does not resume move")
                    .collect()
            }
        }
    }
}
#[test]
fn source_cut_machine_reconciliation_model() {
    let model = ReconcileModel(ReconcileMutant::None);
    crate::model_check::assert_acyclic(&model);
    let checker = model.checker().spawn_bfs().join();
    checker.assert_properties();
    println!(
        "reconciliation: {} total, {} unique",
        checker.state_count(),
        checker.unique_state_count()
    );
    for (mutant, property) in [
        (
            ReconcileMutant::TerminalBeforeReconcile,
            "terminal only after source restored",
        ),
        (
            ReconcileMutant::ContinueAfterFailure,
            "failure does not resume move",
        ),
        (
            ReconcileMutant::ResumeFailedAfterCrash,
            "failure does not resume move",
        ),
    ] {
        let checker = ReconcileModel(mutant).checker().spawn_bfs().join();
        println!(
            "{mutant:?}: {:?}",
            checker.assert_any_discovery(property).into_actions()
        );
    }
}
