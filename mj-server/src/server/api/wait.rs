use super::*;

/// Why the wait loop is running a pass.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Wake {
    /// The first pass, which always decides.
    First,
    /// Something only this session owns moved: its live actor's view, its
    /// durable state while it has no actor, or a deadline its own report set.
    Session,
    /// The controller published a new viewer snapshot. It does that for every
    /// revision of any session, so this pass decides again only when this
    /// session's own published facts changed.
    Published,
}

/// The published facts a wait decides from, apart from the live actor's view.
/// Each has one owner that republishes the viewer snapshot when it changes:
/// the session row and launch failures belong to the viewer projection, and
/// the startup group and sub-agent report to the daemon's durable records,
/// whose every change publishes a revision.
#[derive(Debug, PartialEq)]
struct WaitInputs {
    session: Arc<ViewerSession>,
    launch_failure: Option<crate::server::ViewerLaunchFailure>,
    start_status: Option<StartStatus>,
    child_report: Option<(bool, mj_core::subagent::SubagentReport)>,
    durable_revision: Option<u64>,
}

#[cfg(test)]
thread_local! {
    /// Passes the wait loop skipped because a publication left the waited
    /// session's facts unchanged.
    pub(super) static SKIPPED_WAIT_PASSES: std::cell::Cell<usize> = const { std::cell::Cell::new(0) };
}

pub(super) async fn wait(
    State(state): State<ServerState>,
    Path(session_id): Path<String>,
    Json(request): Json<WaitRequest>,
) -> Result<Json<WaitResponse>, ApiFailure> {
    let answered = wait_for_turn(state.clone(), session_id, request).await;
    // A handoff tears down what a wait reads in no fixed order: the session
    // feed can close before the shutdown signal arrives. A wait is a read, so
    // any failure while the daemon is handing off sends the client to the next
    // daemon rather than reporting the teardown.
    match answered {
        Err(_) if state.handing_off() => Err(ApiFailure::handoff()),
        answered => answered,
    }
}

async fn wait_for_turn(
    state: ServerState,
    session_id: String,
    request: WaitRequest,
) -> Result<Json<WaitResponse>, ApiFailure> {
    let timeout = request.timeout_secs.unwrap_or(DEFAULT_WAIT_SECS);
    if timeout == 0 || timeout > MAX_WAIT_SECS {
        return Err(ApiFailure::bad_request(format!(
            "timeout_secs must be between 1 and {MAX_WAIT_SECS}"
        )));
    }
    let backend = backend(&state)?.clone();
    {
        let snapshot = state.snapshot_rx.borrow();
        require_session_record(&snapshot, &session_id)?;
    }
    let deadline = tokio::time::Instant::now() + Duration::from_secs(timeout);
    let mut snapshot_rx = state.snapshot_rx.clone();
    let mut handle: Option<SessionHandle> = None;
    // What the previous pass decided from, apart from the live actor's view.
    // An idle waiter used to read the store again for every other session's
    // revision, which with many waiters kept the daemon busy opening
    // connections.
    let mut decided: Option<WaitInputs> = None;
    let mut observation = WaitObservation::default();
    let mut relay = None;
    let mut wake = Wake::First;
    let mut report_deadline = None;

    loop {
        // Follow a replacement actor before interpreting a durable turn.
        if handle.as_ref().is_none_or(SessionHandle::is_stopped) {
            handle = backend.session_handle(session_id.clone()).await?;
            if handle.is_some() {
                wake = Wake::Session;
            }
        }
        let durable_revision = backend.wait_revision(&session_id)?;
        // Check shared durable identity before copying reports or interpreting
        // startup steps. Unrelated streaming sessions must cost no such reads.
        let unchanged = {
            let snapshot = snapshot_rx.borrow();
            let session = snapshot
                .sessions
                .get_shared(&session_id)
                .ok_or_else(|| ApiFailure::not_found("unknown session"))?;
            let launch_failure = snapshot
                .launch_failures
                .iter()
                .find(|failure| failure.session_id.as_deref() == Some(session_id.as_str()));
            wake == Wake::Published
                && durable_revision.is_some()
                && decided.as_ref().is_some_and(|decided| {
                    decided.durable_revision == durable_revision
                        && (Arc::ptr_eq(&decided.session, &session) || *decided.session == *session)
                        && decided.launch_failure.as_ref() == launch_failure
                })
        };
        let (start_status, child_report) = if unchanged {
            (None, None)
        } else {
            (
                backend.start_status(session_id.clone()).await?,
                backend.subagent_report(session_id.clone()).await?,
            )
        };
        let inputs = if unchanged {
            None
        } else {
            let snapshot = snapshot_rx.borrow();
            let session = snapshot
                .sessions
                .get_shared(&session_id)
                .ok_or_else(|| ApiFailure::not_found("unknown session"))?;
            let launch_failure = snapshot
                .launch_failures
                .iter()
                .find(|failure| failure.session_id.as_deref() == Some(session_id.as_str()));
            match &decided {
                Some(decided)
                    if wake == Wake::Published
                        && decided.durable_revision == durable_revision
                        && (Arc::ptr_eq(&decided.session, &session)
                            || *decided.session == *session)
                        && decided.launch_failure.as_ref() == launch_failure
                        && decided.start_status == start_status
                        && decided.child_report == child_report =>
                {
                    None
                }
                _ => Some(WaitInputs {
                    session: session.clone(),
                    launch_failure: launch_failure.cloned(),
                    start_status: start_status.clone(),
                    child_report: child_report.clone(),
                    durable_revision,
                }),
            }
        };
        match inputs {
            None => {
                #[cfg(test)]
                SKIPPED_WAIT_PASSES.with(|skipped| skipped.set(skipped.get() + 1));
            }
            Some(inputs) => {
                decided = Some(inputs);
                report_deadline = None;
                let live = handle.as_ref().map(SessionHandle::view);
                relay = live.as_ref().map(RelayHealth::from);
                let durable = match live.as_ref().and_then(|view| view.snapshot.as_ref()) {
                    Some(_) => None,
                    None => backend.turn_state(session_id.clone()).await?,
                };
                // The backend owns what a child's record and worker view say
                // about its processes, as it does for every other reader.
                let child_liveness = if child_report.is_some() {
                    backend.subagent_work_liveness(session_id.clone()).await
                } else {
                    mj_core::subagent::Liveness::default()
                };
                let viewer_session = {
                    let snapshot = snapshot_rx.borrow();
                    let session = snapshot
                        .sessions
                        .get_shared(&session_id)
                        .ok_or_else(|| ApiFailure::not_found("unknown session"))?;
                    observation = build_observation(
                        &snapshot,
                        &session,
                        live.as_ref(),
                        durable.as_ref(),
                        start_status.clone(),
                    );
                    if let Some((handback_tool, report)) = &child_report {
                        let now = mj_core::clock::epoch_millis();
                        observation.work_liveness = child_liveness.clone();
                        observation.apply_subagent_report(*handback_tool, report, now);
                        // A child can briefly lose its actor while a park
                        // lifecycle switches its profile.
                        observation.resuming |=
                            session.operation.as_ref().is_some_and(|operation| {
                                operation.kind == crate::server::ViewerOperationKind::Stop
                            });
                        report_deadline = [
                            reminder_grace_end(&observation, report, now),
                            hold_give_up_end(&observation, now),
                        ]
                        .into_iter()
                        .flatten()
                        .min();
                    }
                    session
                };
                let targeted = targeted_command_result(
                    &backend,
                    &session_id,
                    &request,
                    &observation,
                    live.as_ref(),
                    durable.as_ref(),
                )
                .await?;
                if let Some((result, committed_turn)) = targeted {
                    if let Some(committed_turn) = committed_turn {
                        // A disconnected actor retained a pre-clear snapshot,
                        // while the committed store already recorded the clear
                        // and its post-clear turn state. Rebuild the wait
                        // observation from that committed frontier; non-prompt
                        // commands like `/clear` have no worker-side Jev or
                        // retry state.
                        let snapshot = snapshot_rx.borrow();
                        observation = build_observation(
                            &snapshot,
                            &viewer_session,
                            None,
                            Some(&committed_turn),
                            start_status,
                        );
                        observation.activity =
                            mj_core::activity::while_disconnected(committed_turn.execution, None);
                    }
                    observation.targeted_command_result = Some(result);
                }
                if let Some(decision) = resolve_wait(&observation, &request) {
                    let mut response = finish_wait(
                        &backend,
                        &session_id,
                        &viewer_session,
                        observation,
                        decision,
                        relay,
                    )
                    .await?;
                    response.requested_turn_id = request.turn_id;
                    return Ok(Json(response));
                }
            }
        }

        let changed = async {
            match handle.as_mut() {
                Some(handle) => {
                    let _ = handle.changed().await;
                }
                // No live actor: durable state is the only thing that moves,
                // and it is not a channel, so poll it.
                None => tokio::time::sleep(STOPPED_POLL_INTERVAL).await,
            }
        };
        let report_due = async {
            match report_deadline {
                Some(at) => tokio::time::sleep_until(at).await,
                None => std::future::pending().await,
            }
        };
        tokio::select! {
            () = changed => wake = Wake::Session,
            () = report_due => wake = Wake::Session,
            // A closed snapshot channel means the control loop that publishes
            // session facts is gone. Ignoring the error would spin this loop,
            // because a closed watch reports "changed" immediately and forever.
            published = snapshot_rx.changed() => {
                if published.is_err() {
                    return Err(ApiFailure::unavailable(
                        "the controller stopped publishing session state",
                    ));
                }
                wake = Wake::Published;
            }
            () = tokio::time::sleep_until(deadline) => {
                let snapshot = snapshot_rx.borrow();
                let session = require_session_record(&snapshot, &session_id)?;
                return Ok(Json(timeout_response(
                    session,
                    &observation,
                    &request,
                    timeout,
                    relay,
                )));
            }
            // A wait is a read. When an upgrade handoff ends it, the answer
            // tells the client to ask the next daemon, which waits on.
            () = state.shutdown.cancelled() => {
                return Err(ApiFailure::shutdown(&state));
            }
        }
    }
}

/// The durable result of the command this wait targets, read by the relay
/// acceptance ordinal the caller was handed.
///
/// A `/clear` completes without leaving a turn outcome, so a wait on its
/// ordinal has nothing else to answer from. The read is skipped while that
/// ordinal names a command that cannot have ended — the running turn, or one
/// still queued — so an ordinary prompt wait does not read the session's event
/// log on every pass.
///
/// When a disconnected actor retains a pre-clear snapshot even though the
/// committed store already recorded the command result, this returns that
/// committed `TurnState` alongside the result so the caller rebuilds its
/// observation from the committed frontier without changing how disconnected
/// prompt waits preserve worker-owned Jev/retry state.
async fn targeted_command_result(
    backend: &Arc<dyn SubagentBackend>,
    session_id: &str,
    request: &WaitRequest,
    observation: &WaitObservation,
    live: Option<&mj_client::session::ManagedSessionView>,
    durable: Option<&TurnState>,
) -> Result<Option<(mj_core::event_outcome::CommandResult, Option<TurnState>)>, ApiFailure> {
    let Some(target) = request.turn_id else {
        return Ok(None);
    };
    // The turn that ended is the one the caller asked about; its own outcome
    // answers, and no command result carries that ordinal.
    if observation
        .last_turn_outcome
        .as_ref()
        .is_some_and(|outcome| outcome.accepted_ordinal == Some(target))
    {
        return Ok(None);
    }
    if observation
        .active_turn
        .as_ref()
        .is_some_and(|turn| turn.accepted_ordinal == Some(target))
    {
        return Ok(None);
    }
    let live_snapshot = live.and_then(|view| view.snapshot.as_ref());
    if let Some(snapshot) = live_snapshot
        && live.is_some_and(|view| !view.connected)
    {
        let Some(committed_turn) = backend.turn_state(session_id.to_owned()).await? else {
            return Ok(None);
        };
        let Some(durable_ordinal) = committed_turn.latest_command_result_ordinal else {
            return Ok(None);
        };
        if durable_ordinal < target {
            return Ok(None);
        }
        let Some(recorded) = backend
            .command_result_for_ordinal(session_id.to_owned(), target)
            .await?
        else {
            return Ok(None);
        };
        if recorded.completed_ordinal > durable_ordinal {
            return Ok(None);
        }
        let stale_override = (snapshot.materialized.applied_event_ordinal
            < recorded.completed_ordinal)
            .then_some(committed_turn);
        return Ok(Some((recorded.result, stale_override)));
    }
    let Some(observed_ordinal) = live_snapshot
        .map(|snapshot| snapshot.materialized.applied_event_ordinal)
        .or_else(|| durable.and_then(|state| state.latest_command_result_ordinal))
    else {
        return Ok(None);
    };
    if observed_ordinal < target
        || live_snapshot.is_some_and(|snapshot| {
            snapshot
                .materialized
                .queued_prompts
                .iter()
                .any(|queued| queued.accepted_ordinal == Some(target))
        })
    {
        return Ok(None);
    }
    let Some(recorded) = backend
        .command_result_for_ordinal(session_id.to_owned(), target)
        .await?
    else {
        return Ok(None);
    };
    // Projection commits the sidecar row before the session actor publishes
    // the matching snapshot or the committed turn state updates; wait for the
    // observed frontier to reach `completed_ordinal` so `finish_wait` reports
    // the post-clear state from the same frontier.
    if recorded.completed_ordinal > observed_ordinal {
        return Ok(None);
    }
    Ok(Some((recorded.result, None)))
}

/// When a child's pending report stops waiting on the reminder it was sent.
/// Inside the grace period the report is still owed; after it, the turn's last
/// message stands, and nothing is republished at that moment.
fn reminder_grace_end(
    observation: &WaitObservation,
    report: &mj_core::subagent::SubagentReport,
    now_ms: i64,
) -> Option<tokio::time::Instant> {
    let pending_for = observation.report_pending_for.as_deref()?;
    let reminder = report
        .reminder
        .as_ref()
        .filter(|reminder| reminder.for_command_id == pending_for)?;
    let remaining = reminder
        .sent_at_ms
        .saturating_add(mj_core::subagent::HANDBACK_REMINDER_GRACE_MS)
        .saturating_sub(now_ms);
    // A grace that has already run out leaves the report pending only while
    // the reminder turn runs, and that turn's end is the actor's own change.
    let remaining = u64::try_from(remaining).ok().filter(|&ms| ms > 0)?;
    // One millisecond past the end, so the next pass reads it as over.
    Some(tokio::time::Instant::now() + Duration::from_millis(remaining + 1))
}

/// When a held child's wait on its own processes ends. Nothing is republished
/// at that moment, so the wait wakes itself, one millisecond past it.
fn hold_give_up_end(observation: &WaitObservation, now_ms: i64) -> Option<tokio::time::Instant> {
    let remaining = observation.hold_give_up_at_ms?.saturating_sub(now_ms);
    let remaining = u64::try_from(remaining).ok()?;
    Some(tokio::time::Instant::now() + Duration::from_millis(remaining + 1))
}

fn timeout_response(
    session: &ViewerSession,
    observation: &WaitObservation,
    request: &WaitRequest,
    timeout: u64,
    relay: Option<RelayHealth>,
) -> WaitResponse {
    WaitResponse {
        diagnostic: None,
        pending_elicitations: session.pending_elicitations.clone(),
        usage: None,
        outcome: WaitOutcome::Timeout,
        stop_reason: None,
        // A caller that times out has to decide what to do next, and the one
        // fact that bears on it is whether the harness is still saying
        // anything. Mjolnir will not end the turn for silence on its own, so
        // it reports the silence here and leaves `mj interrupt-turn` to the
        // caller.
        message: Some(
            match session.activity_state.as_ref().and_then(|state| {
                mj_core::activity::silence_note(state, mj_core::clock::epoch_millis())
            }) {
                Some(note) => {
                    format!("the turn was still running after {timeout} seconds, with {note}")
                }
                None => format!("the turn was still running after {timeout} seconds"),
            },
        ),
        final_message: None,
        report_source: None,
        turn_id: request.turn_id.or_else(|| {
            observation
                .active_turn
                .as_ref()
                .and_then(|turn| turn.accepted_ordinal)
        }),
        requested_turn_id: request.turn_id,
        next: observation.next(),
        turn_number: None,
        elapsed_ms: None,
        tool_calls: None,
        capacity_retry: observation
            .capacity_retry
            .as_ref()
            .map(WaitCapacityRetry::from),
        server_retry: observation
            .capacity_retry
            .as_ref()
            .map(WaitCapacityRetry::from),
        retry_assessment_pending: observation.retry_assessment_pending,
        quota_recovery: observation.quota_recovery.clone(),
        relay,
        session: ApiSession::from(session),
    }
}

pub(super) fn build_observation(
    snapshot: &ViewerSnapshot,
    session: &ViewerSession,
    live: Option<&mj_client::session::ManagedSessionView>,
    durable: Option<&TurnState>,
    start_status: Option<StartStatus>,
) -> WaitObservation {
    let launch_failure = (session.lifecycle != ViewerLifecycleCategory::Live)
        .then(|| {
            snapshot
                .launch_failures
                .iter()
                .find(|failure| failure.session_id.as_deref() == Some(session.id.as_str()))
        })
        .flatten();
    let mut observation = WaitObservation {
        activity: session
            .activity_state
            .clone()
            .unwrap_or(mj_core::activity::ActivityState::Unrecognized),
        pending_elicitations: session.pending_elicitations.clone(),
        lifecycle: Some(session.lifecycle),
        resuming: session.operation.as_ref().is_some_and(|operation| {
            matches!(
                operation.kind,
                crate::server::ViewerOperationKind::Create
                    | crate::server::ViewerOperationKind::Resume
            )
        }),
        // The projection forces a close-requested session to `Closing` from
        // the moment the controller takes the request, so this covers the gap
        // before the lifecycle operation itself is registered.
        closing: session.lifecycle == ViewerLifecycleCategory::Suspending,
        // A live session publishes no raw error text, so a reason on one can
        // only be the sentence a failed close recorded.
        close_failure: session
            .launch_error
            .as_ref()
            .filter(|error| mj_core::state::is_public_lifecycle_error(error))
            .filter(|_| session.operation.is_none())
            .cloned(),
        cannot_take_prompt: !session.capabilities.prompt,
        launch_failed: launch_failure.is_some(),
        // The durable row describes this attempt. A workspace notice may
        // still describe an earlier launch of the same session.
        launch_error: session
            .launch_error
            .clone()
            .or_else(|| launch_failure.and_then(|failure| failure.error.clone())),
        capacity_retry: session.capacity_retry.as_deref().cloned(),
        quota_recovery: session.quota_recovery.as_deref().cloned(),
        start_status,
        ..WaitObservation::default()
    };
    if let Some(view) = live
        && view.connected
        && let Some(snapshot) = &view.snapshot
    {
        observation.background_work = Some(ApiBackgroundWork::from(&*snapshot.operational));
        observation.assessment = snapshot.operational.assessment.as_deref().map(Into::into);
    }
    if let Some(snapshot) = live.and_then(|view| view.snapshot.as_ref()) {
        // Use activity and turn facts from the same actor snapshot. The viewer
        // can lag a Jev verdict; a disconnected actor cannot confirm idle.
        observation.activity = if live.is_some_and(|view| view.connected) {
            snapshot.operational.activity_state()
        } else {
            mj_core::activity::while_disconnected(
                snapshot.materialized.execution,
                snapshot.materialized.last_activity_at_ms(),
            )
        };
        // The daemon's quota check is published as the session's
        // activity on top of the worker's, and that is the state the
        // dashboard shows. The actor's own view never carries it.
        if observation.activity.is_idle()
            && session.activity_state == Some(mj_core::activity::ActivityState::CheckingQuota)
        {
            observation.activity = mj_core::activity::ActivityState::CheckingQuota;
        }
        observation
            .pending_elicitations
            .clone_from(&snapshot.materialized.pending_elicitations);
        observation.observe_worker_turn(snapshot);
    } else if let Some(durable) = durable {
        let stale_turn_activity = match &observation.activity {
            mj_core::activity::ActivityState::Turn { .. } => true,
            mj_core::activity::ActivityState::Unknown { last_known, .. } => matches!(
                last_known.as_ref(),
                mj_core::activity::ActivityState::Turn { .. }
            ),
            _ => false,
        };
        if durable.execution == MaterializedExecutionState::Idle && stale_turn_activity {
            observation.activity = mj_core::activity::while_disconnected(durable.execution, None);
        }
        observation.observe_turn(
            durable.execution,
            durable.active_turn.clone(),
            durable.last_turn_outcome.clone(),
            durable.queued_command_ids.clone(),
        );
    }
    observation
}

// Older v1 clients reject unknown fields inside this shared turn type. Usage
// travels in the new top-level wait field and the dedicated usage endpoint.
pub(super) fn api_turn_outcome(mut turn: MaterializedTurnOutcome) -> MaterializedTurnOutcome {
    turn.answered_through = None;
    turn.usage = None;
    turn.diagnostic = None;
    turn
}

pub(super) async fn finish_wait(
    backend: &Arc<dyn SubagentBackend>,
    session_id: &str,
    viewer_session: &ViewerSession,
    observation: WaitObservation,
    decision: WaitDecision,
    relay: Option<RelayHealth>,
) -> Result<WaitResponse, ApiFailure> {
    let mut session = ApiSession::from(viewer_session);
    session.assessment.clone_from(&observation.assessment);
    session.activity_state = Some(observation.activity.clone());
    session.is_idle = observation.activity.is_idle()
        && session.lifecycle == ViewerLifecycleCategory::Live
        && !observation.resuming
        && !observation.closing;
    let stale_own_work = !viewer_session.verdict.idle && session.is_idle;
    let subtree_busy = if stale_own_work {
        viewer_session.verdict.working_descendants > 0 || viewer_session.verdict.review_working
    } else {
        viewer_session.verdict.working
    };
    session.subtree_idle = session.is_idle && !subtree_busy;
    session
        .background_work
        .clone_from(&observation.background_work);
    session
        .last_turn_outcome
        .clone_from(&observation.last_turn_outcome);
    session.last_turn_diagnostic = session
        .last_turn_outcome
        .as_ref()
        .and_then(|turn| turn.diagnostic.clone());
    session.last_turn_outcome = session.last_turn_outcome.map(api_turn_outcome);
    // The published view is a step behind the live actor the decision was
    // read from, so a wait that ended with the turn could report the session
    // as still running (F-12). The live execution state is the newer fact.
    if observation.execution == MaterializedExecutionState::Idle
        && session.chat_phase == crate::server::ViewerChatPhase::Running
    {
        session.chat_phase = crate::server::ViewerChatPhase::Idle;
    }
    let summary = match decision.turn {
        Some(turn) => Some(backend.turn_summary(session_id.to_owned(), turn).await?),
        None => None,
    };
    // A child's report is what it handed back for the turn this answer is
    // about; without one it is that turn's last message, as for any session.
    let decided_turn = observation.last_turn_outcome.as_ref().filter(|turn| {
        turn.turn_start_position.is_some()
            && turn.turn_start_position == decision.turn.map(|turn| turn.start_position)
    });
    let handback = observation
        .handback
        .as_ref()
        .and_then(|(command_id, message)| {
            decided_turn
                .is_some_and(|turn| &turn.command_id == command_id)
                .then(|| message.clone())
        });
    let report_source = (observation.subagent && decision.turn.is_some()).then(|| {
        if handback.is_some() {
            "handback".to_owned()
        } else {
            "last_message".to_owned()
        }
    });
    Ok(WaitResponse {
        diagnostic: observation
            .last_turn_outcome
            .as_ref()
            .filter(|turn| {
                turn.turn_start_position.is_some()
                    && turn.turn_start_position == decision.turn.map(|turn| turn.start_position)
            })
            .and_then(|turn| turn.diagnostic.clone()),
        pending_elicitations: if decision.outcome == WaitOutcome::InputRequired {
            observation.pending_elicitations.clone()
        } else {
            Vec::new()
        },
        usage: observation
            .last_turn_outcome
            .as_ref()
            .filter(|turn| {
                turn.turn_start_position.is_some()
                    && turn.turn_start_position == decision.turn.map(|turn| turn.start_position)
            })
            .and_then(|turn| turn.usage.clone()),
        outcome: decision.outcome,
        stop_reason: decision.stop_reason,
        message: decision.message,
        final_message: handback.or_else(|| {
            summary
                .as_ref()
                .and_then(|summary| summary.final_message.clone())
        }),
        report_source,
        turn_id: decision.turn_id,
        requested_turn_id: None,
        next: observation.next(),
        turn_number: summary.as_ref().map(|summary| summary.turn_number),
        elapsed_ms: summary
            .as_ref()
            .map(|summary| summary.last_changed_at_ms - summary.turn_started_at_ms),
        tool_calls: summary.as_ref().map(|summary| summary.tool_calls),
        quota_recovery: observation.quota_recovery.clone(),
        capacity_retry: observation
            .capacity_retry
            .as_ref()
            .map(WaitCapacityRetry::from),
        server_retry: observation
            .capacity_retry
            .as_ref()
            .map(WaitCapacityRetry::from),
        retry_assessment_pending: observation.retry_assessment_pending,
        relay,
        session,
    })
}
