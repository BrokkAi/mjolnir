use super::*;
use crate::server::api::{SubagentBackend, SubagentCandidate};
use crate::server_runtime::api::{QuotaRead, QuotaWait};
use mj_controller::quota::{ProfileQuota, QuotaRefreshRequest};
use mj_core::continuation::QuotaRecovery;
use mj_core::state::{MoveSessionRequest, QuotaMoveContinuation};

#[derive(Debug)]
pub(super) enum Plan {
    Obsolete,
    Pending(QuotaWait),
    Wait(QuotaRecovery),
    Move {
        request: Box<MoveSessionRequest>,
        destination: String,
        reservation: Option<mj_controller::quota_telemetry::PlacementReservation>,
        /// Why the session moves, as a clause for the destination's notice.
        reason: String,
        fallback: QuotaRecovery,
    },
}
pub(super) type StartMove = Arc<
    dyn Fn(
            MoveSessionRequest,
            String,
            QuotaMoveContinuation,
            mj_controller::upgrade::Work,
        ) -> futures::future::BoxFuture<'static, Result<mj_core::state::MoveOutcome>>
        + Send
        + Sync,
>;

#[allow(clippy::too_many_arguments)]
#[cfg(test)]
pub(super) fn destinations(
    config: &mj_core::config::Config,
    source: &str,
    harness: mj_core::config::HarnessKind,
    model: &str,
    candidates: Vec<SubagentCandidate>,
    now: i64,
    placement: mj_controller::profile_scheduler::Placement,
    category: Option<&str>,
    telemetry: &mj_controller::quota_telemetry::QuotaTelemetrySnapshot,
    power_ranking: &mj_controller::power_ranking::PowerRankingSnapshot,
    session_id: Option<&str>,
) -> Result<Vec<SubagentCandidate>> {
    let mut wrapped = wrap_destinations(
        eligible_destinations(config, source, harness, model, candidates, now),
        model,
    );
    let ctx = mj_controller::profile_scheduler::SchedulingContext {
        placement,
        category,
        ranking_anchor: None,
        telemetry,
        power_ranking,
        now_seconds: now,
        session_id,
    };
    mj_controller::profile_scheduler::draw_scheduled_candidates(&mut wrapped, &ctx)?;
    Ok(wrapped.into_iter().map(|w| w.candidate).collect())
}

fn eligible_destinations(
    config: &mj_core::config::Config,
    source: &str,
    harness: mj_core::config::HarnessKind,
    model: &str,
    mut candidates: Vec<SubagentCandidate>,
    now: i64,
) -> Vec<SubagentCandidate> {
    candidates.retain(|c| {
        c.profile_id != source
            && c.harness == harness
            && config
                .native_continuity(harness, source, &c.profile_id)
                .unwrap_or(false)
            && c.choices.models.iter().any(|choice| choice.value == model)
            && !c.unhealthy.contains_key(model)
            && mj_controller::profile_scheduler::ineligibility(c, model, now).is_none()
    });
    candidates
}

struct DestinationCandidate {
    candidate: SubagentCandidate,
    scheduled: mj_controller::profile_scheduler::ScheduledCandidate,
}
impl AsRef<mj_controller::profile_scheduler::ScheduledCandidate> for DestinationCandidate {
    fn as_ref(&self) -> &mj_controller::profile_scheduler::ScheduledCandidate {
        &self.scheduled
    }
}

fn wrap_destinations(candidates: Vec<SubagentCandidate>, model: &str) -> Vec<DestinationCandidate> {
    candidates
        .into_iter()
        .map(|candidate| {
            let scheduled = mj_controller::profile_scheduler::ScheduledCandidate {
                profile_id: candidate.profile_id.clone(),
                harness: candidate.harness,
                model: model.to_owned(),
                effort: None,
                quota: candidate.quota.clone(),
                may_consume_credits: candidate.may_consume_credits,
                cache_identity: candidate.cache_identity.clone(),
            };
            DestinationCandidate {
                candidate,
                scheduled,
            }
        })
        .collect()
}

fn local_reset(ms: i64) -> Option<String> {
    chrono::DateTime::from_timestamp_millis(ms).map(|time| {
        time.with_timezone(&chrono::Local)
            .format("%Y-%m-%d %H:%M:%S %Z (%:z)")
            .to_string()
    })
}

pub(super) type Resolver = Arc<
    dyn Fn(String, ManagedSessionView) -> futures::future::BoxFuture<'static, Result<Plan>>
        + Send
        + Sync,
>;
/// How far ahead a quota reset may be and still earn an automatic resume.
pub(super) const AUTORESUME_HORIZON_MS: i64 = 16 * 60 * 60 * 1000;

/// Decide the stored deadline and the notice that explains it. A reset beyond
/// the horizon would resume the session against a world that has moved on, so
/// it records the wait rather than scheduling a continuation.
pub(super) fn deadline(
    reset_at_ms: Option<i64>,
    now_ms: i64,
    used_cache: bool,
) -> (Option<i64>, Option<i64>, String) {
    let distant = reset_at_ms.filter(|reset| reset.saturating_sub(now_ms) > AUTORESUME_HORIZON_MS);
    let reset_at_ms = reset_at_ms.filter(|_| distant.is_none());
    let retry_at_ms = reset_at_ms.and_then(|t| t.checked_add(60_000));
    let notice = match (retry_at_ms.and_then(local_reset), distant.and_then(local_reset)) {
        (Some(time), _) => format!(
            "Subscription quota reached. Automatically continuing at {time} (one minute after reset){}.",
            if used_cache {
                "; using last-known quota reset times"
            } else {
                ""
            }
        ),
        (None, Some(time)) => format!(
            "Subscription quota reached. Quota resets at {time}, more than {} hours away; no automatic continuation was scheduled because the pending work would likely be stale by then. Resume the session yourself if the work still applies.",
            AUTORESUME_HORIZON_MS / 3_600_000
        ),
        (None, None) => "Subscription quota reached. No reliable reset time is available from the provider, saved quota data, or this message; automatic continuation was not scheduled.".into(),
    };
    (reset_at_ms, retry_at_ms, notice)
}

pub(super) fn message(snapshot: &mj_core::state::ManagedSessionSnapshot) -> Option<String> {
    use mj_core::transcript::{TranscriptBody, materialized_chunks_text};
    let turn = ended_turn(snapshot)?;
    let reply = snapshot
        .materialized
        .transcript
        .iter()
        .rev()
        .filter(|item| item.position < turn.completed_ordinal)
        .take_while(|item| {
            turn.start_position
                .is_none_or(|start| item.position >= start)
        })
        .find_map(|item| match &item.body {
            TranscriptBody::Agent {
                chunks,
                streaming: false,
            } => Some(materialized_chunks_text(chunks)),
            _ => None,
        })
        .unwrap_or_default();
    let text = match turn.diagnostic {
        Some(diagnostic) => format!("{reply}\nProvider error: {}", diagnostic.message),
        None => reply,
    };
    // Preserve the whole current message; clipping could turn a quotation into
    // an apparent provider failure.
    (!text.trim().is_empty() && text.len() <= mj_core::continuation::ASSISTANT_BYTES)
        .then_some(text)
}

/// The accounting category recorded when a child was registered (`subtle` vs
/// `straightforward`). Read off the event loop; a child registered by an older
/// writer falls back to its latest recorded turn selection.
pub(super) async fn stored_child_category(id: &str) -> Option<String> {
    let session_id = id.to_owned();
    match mj_core::runtime::spawn_blocking(move || {
        mj_controller::database::load_subagent_category(&session_id)
    })
    .await
    {
        Ok(Ok(category)) => category,
        Ok(Err(error)) => {
            tracing::warn!(session = id, %error, "quota Move category lookup failed");
            None
        }
        Err(error) => {
            tracing::warn!(session = id, %error, "quota Move category lookup task failed");
            None
        }
    }
}

pub(super) async fn prepare(
    state: &Arc<RuntimeState>,
    id: &str,
    view: &ManagedSessionView,
) -> Result<Plan> {
    let snapshot = view.snapshot.as_ref().context("missing quota snapshot")?;
    let turn = ended_turn(snapshot).context("missing quota completion")?;
    let (profile_id, profile, child, owned_child, handed_back) = {
        let controller_owner = state.owner();
        let controller = controller_owner.controller();
        let session = controller
            .state
            .sessions
            .get(id)
            .context("session was removed")?;
        (
            session.last_profile.clone(),
            controller
                .config
                .profiles
                .get(&session.last_profile)
                .context("profile was removed")?
                .clone(),
            controller.state.subagents.contains_key(id),
            controller.state.owns_environment(id) == Some(true)
                && controller.state.subagents.contains_key(id),
            controller_owner
                .committed()
                .and_then(|committed| committed.subagent_reports.get(id))
                .and_then(|report| report.handback.as_ref())
                .is_some_and(|handback| handback.answers(turn.key))
                || snapshot
                    .operational
                    .recorded_handbacks
                    .iter()
                    .any(|handback| handback.answers(turn.key)),
        )
    };
    {
        let session_id = id.to_owned();
        let command = turn.key.to_owned();
        let provenance = mj_core::runtime::spawn_blocking(move || {
            mj_controller::database::load_session_turn_profile_current(&session_id, &command)
        })
        .await
        .context("load quota turn profile")??;
        if let Some((turn_profile, current_profile)) = provenance
            && turn_profile != current_profile
        {
            tracing::info!(session=%id, %turn_profile, %current_profile, "quota recovery assessment is obsolete after profile change");
            return Ok(Plan::Obsolete);
        }
    }
    let harness = profile.kind;
    let profile_name = profile_id.clone();
    let request = mj_core::runtime::spawn_blocking(move || {
        QuotaRefreshRequest::for_profile(
            &profile_name,
            &profile,
            std::env::current_dir().unwrap_or_else(|_| std::path::PathBuf::from(".")),
        )
    })
    .await
    .context("prepare quota request")?;
    let identity = request.cache_identity();
    let observed = state
        .quota_report_backend()
        .context("quota report service is unavailable")
        .and_then(|backend| backend.quota_report(&profile_id, &identity));
    let cached = mj_core::runtime::spawn_blocking(move || {
        mj_controller::database::load_quota_cache(&identity)
    })
    .await
    .context("read cached quota resets")?;
    let (observed, wait) = match observed {
        Ok(QuotaRead::Ready(report)) => {
            (Some(report).filter(|report| report.error.is_none()), None)
        }
        Ok(QuotaRead::Pending(wait)) => (None, Some(wait)),
        Err(error) => {
            tracing::warn!(session=id, %error, "quota report unavailable; consulting last known resets");
            (None, None)
        }
    };
    let cached = match cached {
        Ok(report) => report,
        Err(error) => {
            tracing::warn!(session=id, %error, "quota reset cache unavailable");
            None
        }
    };
    let mut windows = observed
        .as_ref()
        .map(|r| r.windows.clone())
        .unwrap_or_default();
    if !observed.as_ref().is_some_and(ProfileQuota::is_usage_priced)
        && let Some(cached) = cached
    {
        mj_controller::quota::merge_reset_windows(&mut windows, &cached.windows);
    }
    let now = chrono::DateTime::from_timestamp_millis(turn.completed_at_ms)
        .context("invalid completion timestamp")?
        .with_timezone(&chrono::Local)
        .fixed_offset();
    let stated = turn
        .diagnostic
        .as_ref()
        .and_then(|d| d.reset_at.as_deref())
        .and_then(|text| mj_controller::quota::normalize_reset_at(text, now))
        .map(|t| mj_controller::quota::StatedReset {
            at: t.timestamp(),
            relative: false,
        })
        .or_else(|| {
            message(snapshot)
                .and_then(|text| mj_controller::quota::message_reset(&text, turn.completed_at_ms))
        });
    let c = &snapshot.operational.continuation;
    let consumed = c
        .quota_recovery
        .as_ref()
        .filter(|r| r.submitted)
        .and_then(|r| r.reset_at_ms)
        .map(|t| t / 1000);
    let model = mj_core::acp::EffectiveSessionConfig::from_operational(
        &snapshot.operational.config,
        &snapshot.operational.config_options,
    )
    .model;
    let windows: Vec<_> = windows
        .into_iter()
        .filter(|w| {
            model
                .as_deref()
                .is_none_or(|m| mj_controller::quota::window_applies(w, m))
        })
        .collect();
    let now_ms = mj_core::clock::epoch_millis();
    let reset = mj_controller::quota::retry_deadline(&windows, stated, now_ms / 1000, consumed);
    if reset.is_none()
        && !handed_back
        && let Some(wait) = wait
    {
        return Ok(Plan::Pending(wait));
    }
    // These are retained poller observations, not a provider query made for
    // this recovery. Attribute the selected reset after model filtering.
    let used_cache = reset.is_some_and(|reset| {
        windows
            .iter()
            .any(|window| window.resets_at_epoch_seconds == Some(reset))
    });
    let (reset_at_ms, retry_at_ms, notice) =
        deadline(reset.and_then(|t| t.checked_mul(1000)), now_ms, used_cache);
    let mut fallback = QuotaRecovery {
        user_command_id: c.user_command_id.clone().context("missing user request")?,
        completed_command_id: turn.key.to_owned(),
        profile_id,
        reset_at_ms,
        retry_at_ms,
        notice,
        submitted: false,
    };
    if child {
        fallback.reset_at_ms = None;
        fallback.retry_at_ms = None;
        fallback.notice = match reset
            .and_then(|time| time.checked_mul(1000))
            .and_then(local_reset)
        {
            Some(time) => format!(
                "Profile {} is out of quota until {time}.",
                fallback.profile_id
            ),
            None => format!(
                "Profile {} is out of quota. The reset time is unknown.",
                fallback.profile_id
            ),
        };
    }
    if !handed_back
        && mj_controller::quota::long_window_stop(
            &windows,
            model.as_deref().unwrap_or(""),
            stated.map(|stated| stated.at),
            reset,
            now_ms / 1000,
        )
    {
        let committed = state.owner().committed().map(|c| c.moves.get(id).cloned());
        let operation = if let Some(operation) = committed {
            operation
        } else {
            let session_id = id.to_owned();
            mj_core::runtime::spawn_blocking(move || {
                mj_controller::database::load_move_operation(&session_id)
            })
            .await
            .context("load quota Move")??
        };
        if let Some(operation) = operation
            && operation.quota_stop_reason.is_some()
            && operation.source_profile_id == fallback.profile_id
            && operation.quota_completed_command_id.as_deref()
                == Some(fallback.completed_command_id.as_str())
        {
            if operation.is_active() || operation.awaits_worker_reload() {
                anyhow::bail!(
                    "quota Move {} is still awaiting recovery",
                    operation.operation_id
                );
            }
            if matches!(
                operation.phase,
                mj_core::state::MovePhase::Failed | mj_core::state::MovePhase::Cancelled
            ) {
                let destination = operation
                    .selection
                    .profile_id
                    .as_deref()
                    .unwrap_or("unknown");
                let error = anyhow::anyhow!(
                    operation
                        .error
                        .clone()
                        .unwrap_or_else(|| "Move was cancelled".to_owned())
                );
                let failure = format!(
                    " The automatic switch to profile {destination} after the quota stop failed: {}.",
                    crate::daemon::session_move::public_quota_failure(
                        &error,
                        &operation.operation_id
                    )
                );
                append_bounded(&mut fallback.notice, &failure);
                return Ok(Plan::Wait(fallback));
            }
        }
        if let Err(error) =
            mj_controller::controller::move_session::in_place::ensure_worker_supports_in_place_move(
                id,
                snapshot
                    .operational
                    .relay_protocol_version
                    .unwrap_or_default(),
                true,
            )
        {
            append_bounded(&mut fallback.notice, &format!(" {error}"));
            return Ok(Plan::Wait(fallback));
        }
        if let Some(model) = model {
            let candidates = match state.quota_report_backend() {
                Some(backend) => match backend.session_profile_candidates().await {
                    Ok(candidates) => Some(candidates.offered),
                    Err(error) => {
                        tracing::warn!(session=id, %error, "quota Move candidates unavailable");
                        None
                    }
                },
                None => None,
            };
            if let Some(candidates) = candidates {
                let config = state.owner().controller().config.clone();
                let source = fallback.profile_id.clone();
                // The reason reads after "because" in the destination's notice.
                let reason = match reset
                    .and_then(|s| s.checked_mul(1000))
                    .and_then(local_reset)
                {
                    Some(time) => format!(
                        "the quota for profile {source} resets at {time}, more than five hours away"
                    ),
                    None => format!("the quota for profile {source} has no known reset time"),
                };
                let placement = if owned_child {
                    mj_controller::profile_scheduler::Placement::Orchestrator
                } else if child {
                    mj_controller::profile_scheduler::Placement::Child
                } else {
                    mj_controller::profile_scheduler::Placement::TopLevel
                };
                let child_kind = child.then(|| {
                    state
                        .owner()
                        .controller()
                        .state
                        .subagents
                        .get(id)
                        .map(|record| record.kind)
                });
                let category: String = if owned_child {
                    "orchestrator".to_owned()
                } else if child {
                    match child_kind.flatten() {
                        Some(mj_core::subagent::SubagentKind::Oracle) => "oracle".to_owned(),
                        Some(mj_core::subagent::SubagentKind::Reviewer) => "reviewer".to_owned(),
                        // Preserve the child's registered accounting category
                        // (`subtle` vs `straightforward`) so the reserve check
                        // classifies this Move correctly.
                        _ => stored_child_category(id)
                            .await
                            .map(|category| category.trim().to_owned())
                            .filter(|category| !category.is_empty())
                            .unwrap_or_else(|| "straightforward".to_owned()),
                    }
                } else {
                    "primary".to_owned()
                };
                let power_ranking = state.power_ranking.snapshot();
                let mut refused = false;
                let mut remaining = wrap_destinations(
                    eligible_destinations(
                        &config,
                        &source,
                        harness,
                        &model,
                        candidates,
                        now_ms / 1000,
                    ),
                    &model,
                );
                while !remaining.is_empty() {
                    let reservation = state.quota_telemetry.draw_and_reserve_for_session(
                        &mut remaining,
                        placement,
                        Some(category.as_str()),
                        None,
                        &power_ranking,
                        now_ms / 1000,
                        id,
                    )?;
                    let Some(reservation) = reservation else {
                        break;
                    };
                    let candidate = remaining.remove(0).candidate;
                    match state
                        .prepare_quota_move(id, &candidate.profile_id, &fallback)
                        .await
                    {
                        Ok(request) => {
                            return Ok(Plan::Move {
                                request: Box::new(request),
                                destination: candidate.profile_id,
                                reservation: Some(reservation),
                                reason,
                                fallback,
                            });
                        }
                        Err(error) => {
                            drop(reservation);
                            refused = true;
                            preparation_refused(
                                &mut fallback.notice,
                                id,
                                &candidate.profile_id,
                                &error,
                                &format!("quota-move-prepare-{id}-{}", turn.completed_ordinal),
                            );
                        }
                    }
                }
                if !refused {
                    append_bounded(
                        &mut fallback.notice,
                        &format!(
                            " No other enabled profile of this harness with quota or paid credits left can take over this session with model {model}."
                        ),
                    );
                }
            }
        } else {
            tracing::warn!(session = id, "quota Move skipped: session model is unknown");
            append_bounded(
                &mut fallback.notice,
                " Automatic Move was skipped because the session's current model is unknown.",
            );
        }
    }
    if child {
        append_bounded(
            &mut fallback.notice,
            " Start a new sub-agent or send again after quota resets.",
        );
    }
    Ok(Plan::Wait(fallback))
}

pub(super) fn preparation_refused(
    notice: &mut String,
    session: &str,
    profile: &str,
    error: &anyhow::Error,
    reference: &str,
) {
    tracing::info!(session, profile, reference, error=%format!("{error:#}"), "quota Move preparation refused");
    append_bounded(
        notice,
        &format!(
            " Automatic Move to profile {profile} was refused: {}.",
            crate::daemon::session_move::public_quota_failure(error, reference)
        ),
    );
}

/// The longest notice the worker accepts in a `SetQuotaRecovery` (checked in
/// `mj-worker/src/relay/commands.rs`).
pub(super) const NOTICE_BYTES: usize = 4096;

/// Appends `suffix` to `notice`, cutting the suffix on a character boundary and
/// ending it with an ellipsis when the whole would pass the worker's limit.
pub(super) fn append_bounded(notice: &mut String, suffix: &str) {
    let room = NOTICE_BYTES.saturating_sub(notice.len());
    if suffix.len() <= room {
        notice.push_str(suffix);
        return;
    }
    const ELLIPSIS: &str = "…";
    let keep = suffix.floor_char_boundary(room.saturating_sub(ELLIPSIS.len()));
    notice.push_str(&suffix[..keep]);
    if room >= ELLIPSIS.len() {
        notice.push_str(ELLIPSIS);
    }
}

fn cursor(view: &ManagedSessionView) -> Result<RelayCursor> {
    let s = view.snapshot.as_ref().context("missing relay snapshot")?;
    Ok(RelayCursor {
        ordinal: s.operational.latest_ordinal,
        digest: s.operational.latest_digest.clone(),
    })
}

#[derive(Clone)]
pub(super) struct Schedule {
    command_id: String,
    command: RelayCommand,
    state: ScheduleState,
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum ScheduleState {
    Unconfirmed,
    Accepted,
    Finished,
}

pub(super) fn unanswered(env: &Environment, id: &str) -> bool {
    env.schedules
        .lock()
        .unwrap()
        .get(id)
        .is_some_and(|saved| saved.state != ScheduleState::Finished)
}

pub(super) fn finished(env: &Environment, id: &str, view: &ManagedSessionView) -> bool {
    wait_command_id(view).is_some_and(|id_for_turn| {
        env.schedules.lock().unwrap().get(id).is_some_and(|saved| {
            saved.state == ScheduleState::Finished && saved.command_id == id_for_turn
        })
    })
}

fn wait_command_id(view: &ManagedSessionView) -> Option<String> {
    let turn = ended_turn(view.snapshot.as_ref()?)?;
    Some(format!("quota-schedule-{}", turn.completed_ordinal))
}

fn admit(env: &Environment, id: &str) -> Result<mj_controller::recovery_gate::RecoveryAttempt> {
    env.session_gate
        .try_start(
            id,
            mj_controller::recovery_gate::BackgroundWork::QuotaScheduling,
        )
        .map_err(|refusal| {
            tracing::info!(session = id, holders = ?refusal.holders, "quota scheduling deferred");
            anyhow::anyhow!(
                "quota scheduling deferred by {}",
                refusal.holders.join(", ")
            )
        })
}

fn invalid_request(error: &anyhow::Error) -> bool {
    error
        .downcast_ref::<mj_controller::session_manager::SubmitRefusalCode>()
        .is_some_and(|code| code.0 == mj_core::relay::RelayErrorCode::InvalidRequest)
}

fn same_wait_frontier(
    env: &Environment,
    id: &str,
    view: &ManagedSessionView,
    current: &ManagedSessionView,
    recovery: &QuotaRecovery,
) -> bool {
    quota_schedulable(current)
        && (env.profile)(id).as_deref() == Some(&recovery.profile_id)
        && current.snapshot.as_ref().is_some_and(|s| {
            s.operational.continuation.user_command_id.as_ref() == Some(&recovery.user_command_id)
                && s.operational.continuation.completed_command_id.as_ref()
                    == Some(&recovery.completed_command_id)
        })
        && evidence_ordinal(current) == evidence_ordinal(view)
}

pub(super) async fn wait(
    env: &Environment,
    id: &str,
    view: &ManagedSessionView,
    recovery: Option<QuotaRecovery>,
) -> Result<Box<ManagedSessionView>> {
    let admission = admit(env, id)?;
    let handle = env
        .control
        .wait_for_session(id, Duration::from_secs(5))
        .await?;
    let current = handle.view();
    let previous = env.schedules.lock().unwrap().get(id).cloned();
    let mut schedule =
        if let Some(previous) = previous.filter(|saved| saved.state != ScheduleState::Finished) {
            previous
        } else {
            let recovery = recovery.context("no unanswered quota Wait")?;
            if finished(env, id, view) {
                return Ok(Box::new(current));
            }
            let c = &current
                .snapshot
                .as_ref()
                .context("missing quota snapshot")?
                .operational
                .continuation;
            if c.quota_recovery
                .as_ref()
                .is_some_and(|r| r.completed_command_id == recovery.completed_command_id)
            {
                return Ok(Box::new(current));
            }
            ensure!(
                (env.claim)(id) == Claim::Allowed
                    && same_wait_frontier(env, id, view, &current, &recovery),
                "quota evidence changed during refresh"
            );
            Schedule {
                command_id: wait_command_id(view).context("missing quota completion")?,
                command: RelayCommand::SetQuotaRecovery {
                    expected: cursor(&current)?,
                    recovery: Some(Box::new(recovery)),
                },
                state: ScheduleState::Unconfirmed,
            }
        };
    ensure!(
        !admission.load(Ordering::Acquire),
        "quota scheduling preempted"
    );
    if schedule.state == ScheduleState::Unconfirmed {
        // Keep the exact request until the worker acknowledges or refuses it.
        env.schedules
            .lock()
            .unwrap()
            .insert(id.to_owned(), schedule.clone());
        match handle
            .submit(schedule.command_id.clone(), schedule.command.clone())
            .await
        {
            Ok(_) => {
                schedule.state = ScheduleState::Accepted;
                env.schedules
                    .lock()
                    .unwrap()
                    .insert(id.to_owned(), schedule.clone());
            }
            Err(error) if invalid_request(&error) => {
                tracing::warn!(session=id, command_id=%schedule.command_id, error=?error,
                    "quota command ID explicitly refused; completion will not be resubmitted");
                schedule.state = ScheduleState::Finished;
                env.schedules
                    .lock()
                    .unwrap()
                    .insert(id.to_owned(), schedule.clone());
            }
            Err(error)
                if error
                    .downcast_ref::<mj_client::session::Refused>()
                    .is_some() =>
            {
                tracing::info!(session=id, command_id=%schedule.command_id, %error,
                    "quota Wait refused by worker");
                env.schedules.lock().unwrap().remove(id);
                let current_view = handle.view();
                if wait_command_id(&current_view).as_deref() != Some(schedule.command_id.as_str()) {
                    return Ok(Box::new(current_view));
                }
                return Err(error);
            }
            Err(error) => return Err(error),
        }
    }
    if schedule.state == ScheduleState::Accepted {
        handle.sync_now().await?;
        schedule.state = ScheduleState::Finished;
        env.schedules
            .lock()
            .unwrap()
            .insert(id.to_owned(), schedule);
    }
    ensure!(
        !admission.load(Ordering::Acquire),
        "quota scheduling preempted"
    );
    Ok(Box::new(handle.view()))
}

pub(super) async fn schedule(
    env: &Environment,
    id: &str,
    view: ManagedSessionView,
    plan: Plan,
    gate: &Arc<mj_controller::upgrade::Gate>,
    work: Option<mj_controller::upgrade::Work>,
) -> Result<Option<Box<ManagedSessionView>>> {
    let (fallback, _work) = match plan {
        Plan::Wait(recovery) => (recovery, work),
        Plan::Move {
            request,
            destination,
            reservation,
            reason,
            mut fallback,
        } => {
            if let Some(handle) = env.control.find_session(id).await? {
                let current = handle.view();
                if current.connected
                    && current.snapshot.as_ref().is_some_and(|snapshot| {
                        snapshot
                            .operational
                            .recorded_handbacks
                            .iter()
                            .any(|handback| handback.answers(&fallback.completed_command_id))
                    })
                {
                    drop(reservation);
                    fallback.reset_at_ms = None;
                    fallback.retry_at_ms = None;
                    return wait(env, id, &current, Some(fallback)).await.map(Some);
                }
            }
            let continuation = if view
                .snapshot
                .as_ref()
                .is_some_and(|s| goal_resumes_after_quota(&s.operational))
            {
                QuotaMoveContinuation::ResumeGoal
            } else {
                QuotaMoveContinuation::Prompt
            };
            let reference = request.preparation.operation_id.clone();
            let result = (env.start_quota_move)(
                *request,
                reason,
                continuation,
                work.context("missing quota admission")?,
            )
            .await;
            let (error, recovery) = match result {
                Ok(outcome) if outcome.outcome == "completed" => {
                    if let Some(reservation) = reservation {
                        reservation.commit(Some(id.to_owned()));
                    }
                    return Ok(None);
                }
                Ok(outcome) if outcome.outcome == "interrupted" => {
                    drop(reservation);
                    tracing::info!(session=id, %reference, "quota Move source stop is awaiting recovery");
                    return Err(anyhow::anyhow!(
                        "quota Move {reference} is awaiting recovery"
                    ));
                }
                Ok(outcome) => (
                    anyhow::anyhow!("Move {}: {:?}", outcome.outcome, outcome.error),
                    outcome.recovery,
                ),
                Err(error) => (error, None),
            };
            drop(reservation);
            tracing::warn!(session=id, profile=%destination, %reference, error=%format!("{error:#}"), "quota Move did not complete");
            let mut failure = format!(
                "The automatic switch to profile {destination} after the quota stop failed: {}.",
                crate::daemon::session_move::public_quota_failure(&error, &reference)
            );
            if let Some(recovery) = recovery {
                failure.push(' ');
                failure.push_str(&recovery);
            }
            if let Some(runtime) = &env.child_switch_runtime {
                runtime.push_notice(id, failure.clone());
            }
            append_bounded(&mut fallback.notice, &format!(" {failure}"));
            let result = async {
                let _work = gate.enter_unless_draining("quota Wait")?;
                wait(env, id, &view, Some(fallback.clone())).await.map(Some)
            }
            .await;
            // Retry an unanswered exchange, transient refusal/draining, or
            // temporary worker disconnect; stop only once the session leaves
            // the source profile or a connected snapshot shows the turn changed.
            if let Err(error) = &result
                && !unanswered(env, id)
            {
                let source_moved_on = (env.profile)(id).as_deref() != Some(&fallback.profile_id)
                    || env
                        .control
                        .find_session(id)
                        .await
                        .ok()
                        .flatten()
                        .is_some_and(|handle| {
                            let current = handle.view();
                            current.connected
                                && !same_wait_frontier(env, id, &view, &current, &fallback)
                        });
                if source_moved_on {
                    tracing::info!(session=id, %reference, %error, "could not record quota Wait after Move");
                    return Ok(None);
                }
            }
            return result;
        }
        Plan::Obsolete | Plan::Pending(_) => unreachable!("quota plan is not ready for submission"),
    };
    wait(env, id, &view, Some(fallback)).await.map(Some)
}

pub(super) async fn resume(
    env: &Environment,
    id: &str,
    view: &ManagedSessionView,
    clear: bool,
) -> Result<Box<ManagedSessionView>> {
    let admission = admit(env, id)?;
    async {
        let handle = env
            .control
            .wait_for_session(id, Duration::from_secs(5))
            .await?;
        let current = handle.view();
        let recovery = current
            .snapshot
            .as_ref()
            .and_then(|s| s.operational.continuation.quota_recovery.as_ref())
            .context("quota recovery was cancelled")?;
        ensure!(
            view.snapshot
                .as_ref()
                .and_then(|s| s.operational.continuation.quota_recovery.as_ref())
                == Some(recovery),
            "quota recovery changed"
        );
        let ordinal = current
            .snapshot
            .as_ref()
            .and_then(ended_turn)
            .context("missing blocked turn")?
            .completed_ordinal;
        let (command_id, command) = if clear {
            (
                format!("quota-cancel-{ordinal}"),
                RelayCommand::SetQuotaRecovery {
                    expected: cursor(&current)?,
                    recovery: None,
                },
            )
        } else {
            ensure!(
                (env.claim)(id) == Claim::Allowed
                    && quota_resumable(&current)
                    && (env.profile)(id).as_deref() == Some(&recovery.profile_id),
                "quota recovery no longer allowed"
            );
            let s = current.snapshot.as_ref().unwrap();
            // Older workers would take the command for a user's plain resume.
            if goal_resumes_after_quota(&s.operational) {
                // Restarting the goal restarts its own loop; a continuation
                // prompt would get one turn and leave the goal stopped.
                (
                    format!(
                        "{}{ordinal}",
                        mj_core::continuation::QUOTA_GOAL_RESUME_PREFIX
                    ),
                    RelayCommand::GoalControl {
                        action: mj_core::goal::GoalControlAction::Resume,
                    },
                )
            } else {
                (
                    mj_core::continuation::GeneratedPrompt::QuotaRetry.command_id(ordinal),
                    RelayCommand::ResumeAfterQuota {
                        expected: cursor(&current)?,
                        completed_command_id: recovery.completed_command_id.clone(),
                    },
                )
            }
        };
        ensure!(
            !admission.load(Ordering::Acquire),
            "quota continuation preempted"
        );
        handle.submit(command_id, command).await?;
        handle.sync_now().await?;
        Ok(Box::new(handle.view()))
    }
    .await
}

#[cfg(all(test, unix))]
mod tests {
    use super::*;
    use mj_controller::controller::test_support::{IsolatedTest, test_name};
    use mj_core::config::{HarnessKind, HarnessProfile};

    // Hard-won: default models were omitted from accepted overrides, silently preventing quota Move.
    #[tokio::test]
    async fn quota_for_an_owned_child_selects_the_in_place_move() {
        quota_child_move(true, true, false).await;
    }

    #[tokio::test]
    async fn quota_for_a_borrowed_child_selects_the_in_place_move() {
        quota_child_move(false, true, false).await;
    }

    #[tokio::test]
    async fn quota_move_reports_an_unknown_model() {
        quota_child_move(true, false, false).await;
    }

    #[tokio::test]
    async fn worker_handback_blocks_child_quota_move_before_store_sync() {
        quota_child_move(false, true, true).await;
    }

    async fn quota_child_move(owned: bool, has_model: bool, handed_back: bool) {
        let name = if handed_back {
            "worker_handback_blocks_child_quota_move_before_store_sync"
        } else if !has_model {
            "quota_move_reports_an_unknown_model"
        } else if owned {
            "quota_for_an_owned_child_selects_the_in_place_move"
        } else {
            "quota_for_a_borrowed_child_selects_the_in_place_move"
        };
        const MARKER: &str = "MJ_QUOTA_OWNED_CHILD_TEST";
        if std::env::var_os(MARKER).is_none() {
            let root = tempfile::tempdir().unwrap();
            IsolatedTest::new(test_name(module_path!(), name))
                .env(MARKER, "1")
                .isolated_store(root.path())
                .run();
            return;
        }
        let _writer = mj_controller::database::install_isolated_test_writer();
        use crate::daemon::tests::{
            runtime_test_session, runtime_test_subagent, test_runtime_state_with,
        };
        use mj_core::state::SessionState;
        let mut config = Config::default();
        for id in ["source", "destination"] {
            let home = mj_core::config::DataLayout::current().root().join(id);
            std::fs::create_dir_all(&home).unwrap();
            config
                .profiles
                .insert(id.into(), HarnessProfile::new(HarnessKind::Claude, home));
        }
        let workspace = mj_core::workspace::DEFAULT_WORKSPACE_ID;
        let mut parent = runtime_test_session("parent-session", workspace, SessionState::Running);
        parent.target = Some(Box::new(mj_core::state::TargetLocator::LocalBare {
            worker_root: mj_core::config::DataLayout::current()
                .root()
                .join("parent-session"),
        }));
        let mut owner = runtime_test_session("owner-session", workspace, SessionState::Parked);
        owner.harness_kind = HarnessKind::Claude;
        owner.last_profile = "source".into();
        config
            .targets
            .insert("local".into(), mj_core::config::TargetTemplate::LocalBare);
        let checkout = mj_core::config::DataLayout::current()
            .root()
            .join("checkout");
        std::fs::create_dir_all(&checkout).unwrap();
        parent.project_directory = Some(checkout.clone());
        owner.project_directory = Some(checkout);
        owner.target = Some(Box::new(mj_core::state::TargetLocator::LocalBare {
            worker_root: mj_core::config::DataLayout::current()
                .root()
                .join("owner-session"),
        }));
        mj_controller::database::save_session(&parent).unwrap();
        mj_controller::database::register_subagent_with_startup(
            &owner,
            &runtime_test_subagent("owner-session", "parent-session"),
            vec![],
            None,
            None,
            owned,
        )
        .unwrap();
        config.save().unwrap();
        let state = test_runtime_state_with(Controller {
            config: config.clone(),
            state: mj_controller::database::load_state().unwrap(),
        });
        let catalog = mj_controller::profile_catalog::ProfileCatalog::with_probe(
            mj_controller::profile_catalog::counting_probe(Arc::new(
                std::sync::atomic::AtomicUsize::new(0),
            )),
        );
        catalog.sync_now(&config).await;
        assert!(state.profile_catalog.set(catalog.clone()).is_ok());
        let backend = Arc::new(
            crate::server_runtime::api::ApiBackend::new(
                state.session_manager.client(),
                Arc::new(|_| None),
                state.clone(),
            )
            .with_profile_catalog(catalog),
        );
        state.install_report_backend(&backend);

        let mut view = super::super::tests::view("owner-session", true);
        super::super::tests::quota_assessed(&mut view);
        view.snapshot
            .as_mut()
            .unwrap()
            .operational
            .relay_protocol_version = Some(mj_core::relay::RELAY_PROTOCOL_VERSION);
        view.snapshot
            .as_mut()
            .unwrap()
            .operational
            .native_session_id = Some("native-owner".into());
        let snapshot = view.snapshot.as_mut().unwrap();
        if handed_back {
            snapshot
                .operational
                .recorded_handbacks
                .push(mj_core::subagent::SubagentHandback {
                    command_id: "request".into(),
                    message: "Finished".into(),
                    recorded_at_ms: mj_core::clock::epoch_millis(),
                });
        }
        snapshot.operational.config.clear();
        snapshot
            .operational
            .config
            .insert("mode".into(), "agent".into());
        if has_model {
            snapshot.operational.config_options = vec![
                serde_json::from_value(serde_json::json!({
                    "id": "model", "name": "Model", "type": "select",
                    "currentValue": "destination-model",
                    "options": [{"value": "destination-model", "name": "Destination"}]
                }))
                .unwrap(),
            ]
            .into();
        }
        let now = mj_core::clock::epoch_millis();
        let turn = snapshot.materialized.last_turn_outcome.as_mut().unwrap();
        turn.completed_at_ms = now;
        turn.diagnostic = Some(mj_core::diagnostic::TurnDiagnostic {
            message: "usage limit reached".into(),
            code: Some("usageLimitExceeded".into()),
            http_status: None,
            reset_at: Some((now / 1000 + 10 * 3600).to_string()),
            retry_after_seconds: None,
            login_fingerprint: None,
        });
        let plan = prepare(&state, "owner-session", &view).await.unwrap();
        if handed_back {
            assert!(
                matches!(&plan, Plan::Wait(fallback) if fallback.retry_at_ms.is_none()),
                "{plan:?}"
            );
            return;
        }
        if !has_model {
            assert!(
                matches!(&plan, Plan::Wait(fallback) if fallback.notice.contains("Automatic Move was skipped because the session's current model is unknown.")),
                "{plan:?}"
            );
            return;
        }
        if let Plan::Wait(ref fallback) = plan {
            let result = state
                .prepare_quota_move("owner-session", "destination", fallback)
                .await;
            panic!("quota Move unexpectedly refused: {result:#?}");
        }
        assert!(
            matches!(&plan, Plan::Move { destination, .. } if destination == "destination"),
            "{plan:?}"
        );
    }
}
