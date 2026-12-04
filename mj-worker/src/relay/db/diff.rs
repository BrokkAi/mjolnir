use anyhow::{Context, Result};
use mj_core::relay::RelaySnapshot;
use rusqlite::{Connection, Transaction, params};
use serde::Serialize;
use serde_json::{Map, Value};
use std::collections::{BTreeMap, BTreeSet};

const PART_NAMES: &[&str] = &[
    "native_session",
    "turn_controls",
    "prompt_contexts",
    "assessment_attention",
    "delegation_guardian",
    "holds",
    "command_meta",
    "mailbox_pending",
    "execution_activity",
];

use std::sync::Arc;

fn arc_eq<T: PartialEq>(a: &Arc<T>, b: &Arc<T>) -> bool {
    Arc::ptr_eq(a, b) || a == b
}
fn option_arc_eq<T: PartialEq>(a: &Option<Arc<T>>, b: &Option<Arc<T>>) -> bool {
    match (a, b) {
        (Some(a), Some(b)) => arc_eq(a, b),
        (None, None) => true,
        _ => false,
    }
}
pub(super) enum SnapshotDiff {
    /// Only `latest_ordinal`/`latest_digest`/`acknowledged_through`/`acknowledged_digest`
    /// and pure deletions of `deleted_commands` in `commands` changed.
    FrontierOnly { deleted_commands: Vec<String> },
    /// At least one other snapshot field, state part, or collection entry changed.
    Full,
}

pub(super) struct PairSyncResult {
    pub(super) upserted: bool,
    pub(super) deleted: Vec<String>,
}

fn write_part(
    tx: &Transaction<'_>,
    name: &str,
    part: &Map<String, Value>,
    only_frontier: &mut bool,
) -> Result<()> {
    *only_frontier = false;
    tx.execute(
        "INSERT OR REPLACE INTO state_parts(part,payload_json) VALUES(?1,?2)",
        params![name, serde_json::to_string(part)?],
    )?;
    Ok(())
}

pub(super) fn persist_snapshot_diff(
    tx: &Transaction<'_>,
    prev: Option<&RelaySnapshot>,
    next: &RelaySnapshot,
) -> Result<SnapshotDiff> {
    let mut only_frontier = prev.is_some();
    let RelaySnapshot {
        review_open,
        recorded_handbacks,
        locally_reported_finishes,
        completed_reply_message,
        managed_subagent,
        work_liveness,
        harness_turn_work,
        handback_checks,
        latest_prompt_accepted_ordinal,
        assessment_questions,
        pending_elicitations,
        assessment,
        request,
        notification_stack,
        notifications_read_through,
        person_input_through,
        assessment_context,
        trusted_user_inputs,
        delegated_parent_instructions,
        delegated_parent_instructions_omitted,
        prior_guardian_reviews,
        turn_completion,
        continuation,
        steering,
        cancel_steer_receivers,
        cancelling_prompt_id,
        native_agents,
        native_agent_replay,
        goal,
        capacity_retry,
        retry_assessment,
        activity_turn_started_at_ms,
        store_id,
        format_version,
        idle_since_ms,
        activity_was_idle,
        session_id,
        execution,
        latest_ordinal,
        latest_digest,
        acknowledged_through,
        acknowledged_digest,
        recovery_floor_ordinal,
        recovery_floor_digest,
        native_session_id,
        native_continuity_lost,
        replaced_unused_native_session_id,
        native_session_used,
        native_use_evidence,
        command_retention,
        initial_command_ids,
        legacy_command_retention,
        native_session_opened_ordinal,
        restored_native_session_unused,
        agent_capabilities,
        agent_info,
        runtime,
        config_options,
        modes,
        available_commands,
        config,
        accepted_launch,
        active_prompt,
        queued_prompts,
        pending_prompt_context,
        pending_user_shell_contexts,
        pending_mailbox_events,
        mailbox_hook_lease,
        delivered_mailbox_event_keys,
        mailbox_prompt_contexts,
        quota_interrupted_input,
        quota_prompt_contexts,
        steered_prompt_contexts,
        frozen_prompt_contexts,
        active_user_shells,
        command_ledger_seal,
        checkpoint_barrier,
        checkpoint_ready_through,
        checkpoint_ready_digest,
        harness_turn,
        last_harness_turn_started_ordinal,
        cancelling_harness_turn,
        retained_command_receipts,
        cancelled_command_admissions,
        handled_commands,
        dispatches,
        in_place_move_hold,
    } = next;
    if prev.is_some_and(|p| {
        p.store_id != *store_id
            || p.session_id != *session_id
            || p.recovery_floor_ordinal != *recovery_floor_ordinal
            || p.recovery_floor_digest != *recovery_floor_digest
    }) {
        only_frontier = false;
    }
    if prev.is_none_or(|p| {
        p.store_id != *store_id
            || p.session_id != *session_id
            || p.latest_ordinal != *latest_ordinal
            || p.latest_digest != *latest_digest
            || p.acknowledged_through != *acknowledged_through
            || p.acknowledged_digest != *acknowledged_digest
            || p.recovery_floor_ordinal != *recovery_floor_ordinal
            || p.recovery_floor_digest != *recovery_floor_digest
    }) {
        tx.execute("UPDATE meta SET store_id=?1, session_id=?2, latest_ordinal=?3, latest_digest=?4, acknowledged_through=?5, acknowledged_digest=?6, recovery_floor_ordinal=?7, recovery_floor_digest=?8 WHERE id=1", params![store_id,session_id,latest_ordinal,latest_digest,acknowledged_through,acknowledged_digest,recovery_floor_ordinal,recovery_floor_digest])?;
    }
    if prev.is_none_or(|p| {
        p.native_session_id != *native_session_id
            || p.native_continuity_lost != *native_continuity_lost
            || p.replaced_unused_native_session_id != *replaced_unused_native_session_id
            || p.native_session_used != *native_session_used
            || p.native_use_evidence != *native_use_evidence
            || p.native_session_opened_ordinal != *native_session_opened_ordinal
            || p.restored_native_session_unused != *restored_native_session_unused
            || p.agent_capabilities != *agent_capabilities
            || p.agent_info != *agent_info
            || p.runtime != *runtime
            || p.native_agent_replay.is_some() != native_agent_replay.is_some()
    }) {
        let mut value = Map::new();
        value.insert(
            stringify!(native_session_id).into(),
            serde_json::to_value(native_session_id)?,
        );
        value.insert(
            stringify!(native_continuity_lost).into(),
            serde_json::to_value(native_continuity_lost)?,
        );
        value.insert(
            stringify!(replaced_unused_native_session_id).into(),
            serde_json::to_value(replaced_unused_native_session_id)?,
        );
        value.insert(
            stringify!(native_session_used).into(),
            serde_json::to_value(native_session_used)?,
        );
        value.insert(
            stringify!(native_use_evidence).into(),
            serde_json::to_value(native_use_evidence)?,
        );
        value.insert(
            stringify!(native_session_opened_ordinal).into(),
            serde_json::to_value(native_session_opened_ordinal)?,
        );
        value.insert(
            stringify!(restored_native_session_unused).into(),
            serde_json::to_value(restored_native_session_unused)?,
        );
        value.insert(
            stringify!(agent_capabilities).into(),
            serde_json::to_value(agent_capabilities)?,
        );
        value.insert(
            stringify!(agent_info).into(),
            serde_json::to_value(agent_info)?,
        );
        value.insert(stringify!(runtime).into(), serde_json::to_value(runtime)?);
        value.insert(
            "replay_present".into(),
            serde_json::json!(native_agent_replay.is_some()),
        );
        write_part(tx, "native_session", &value, &mut only_frontier)?;
    }
    if prev.is_none_or(|p| {
        p.turn_completion != *turn_completion
            || p.continuation != *continuation
            || p.steering != *steering
            || p.cancel_steer_receivers != *cancel_steer_receivers
            || p.cancelling_prompt_id != *cancelling_prompt_id
            || p.capacity_retry != *capacity_retry
            || p.harness_turn != *harness_turn
            || p.last_harness_turn_started_ordinal != *last_harness_turn_started_ordinal
            || p.cancelling_harness_turn != *cancelling_harness_turn
    }) {
        let mut value = Map::new();
        value.insert(
            stringify!(turn_completion).into(),
            serde_json::to_value(turn_completion)?,
        );
        value.insert(
            stringify!(continuation).into(),
            serde_json::to_value(continuation)?,
        );
        value.insert(stringify!(steering).into(), serde_json::to_value(steering)?);
        value.insert(
            stringify!(cancel_steer_receivers).into(),
            serde_json::to_value(cancel_steer_receivers)?,
        );
        value.insert(
            stringify!(cancelling_prompt_id).into(),
            serde_json::to_value(cancelling_prompt_id)?,
        );
        value.insert(
            stringify!(capacity_retry).into(),
            serde_json::to_value(capacity_retry)?,
        );
        value.insert(
            stringify!(harness_turn).into(),
            serde_json::to_value(harness_turn)?,
        );
        value.insert(
            stringify!(last_harness_turn_started_ordinal).into(),
            serde_json::to_value(last_harness_turn_started_ordinal)?,
        );
        value.insert(
            stringify!(cancelling_harness_turn).into(),
            serde_json::to_value(cancelling_harness_turn)?,
        );
        write_part(tx, "turn_controls", &value, &mut only_frontier)?;
    }
    if prev.is_none_or(|p| {
        p.active_prompt != *active_prompt
            || p.queued_prompts != *queued_prompts
            || p.pending_prompt_context != *pending_prompt_context
            || p.pending_user_shell_contexts != *pending_user_shell_contexts
            || p.mailbox_prompt_contexts != *mailbox_prompt_contexts
            || p.quota_interrupted_input != *quota_interrupted_input
            || p.quota_prompt_contexts != *quota_prompt_contexts
            || p.steered_prompt_contexts != *steered_prompt_contexts
            || p.frozen_prompt_contexts != *frozen_prompt_contexts
            || p.active_user_shells != *active_user_shells
    }) {
        let mut value = Map::new();
        value.insert(
            stringify!(active_prompt).into(),
            serde_json::to_value(active_prompt)?,
        );
        value.insert(
            stringify!(queued_prompts).into(),
            serde_json::to_value(queued_prompts)?,
        );
        value.insert(
            stringify!(pending_prompt_context).into(),
            serde_json::to_value(pending_prompt_context)?,
        );
        value.insert(
            stringify!(pending_user_shell_contexts).into(),
            serde_json::to_value(pending_user_shell_contexts)?,
        );
        value.insert(
            stringify!(mailbox_prompt_contexts).into(),
            serde_json::to_value(mailbox_prompt_contexts)?,
        );
        value.insert(
            stringify!(quota_interrupted_input).into(),
            serde_json::to_value(quota_interrupted_input)?,
        );
        value.insert(
            stringify!(quota_prompt_contexts).into(),
            serde_json::to_value(quota_prompt_contexts)?,
        );
        value.insert(
            stringify!(steered_prompt_contexts).into(),
            serde_json::to_value(steered_prompt_contexts)?,
        );
        value.insert(
            stringify!(frozen_prompt_contexts).into(),
            serde_json::to_value(frozen_prompt_contexts)?,
        );
        value.insert(
            stringify!(active_user_shells).into(),
            serde_json::to_value(active_user_shells)?,
        );
        write_part(tx, "prompt_contexts", &value, &mut only_frontier)?;
    }
    if prev.is_none_or(|p| {
        p.completed_reply_message != *completed_reply_message
            || p.assessment_questions != *assessment_questions
            || !option_arc_eq(&p.assessment, assessment)
            || p.request != *request
            || !arc_eq(&p.notification_stack, notification_stack)
            || p.notifications_read_through != *notifications_read_through
            || p.person_input_through != *person_input_through
            || !option_arc_eq(&p.assessment_context, assessment_context)
            || p.retry_assessment != *retry_assessment
    }) {
        let mut value = Map::new();
        value.insert(
            stringify!(completed_reply_message).into(),
            serde_json::to_value(completed_reply_message)?,
        );
        value.insert(
            stringify!(assessment_questions).into(),
            serde_json::to_value(assessment_questions)?,
        );
        value.insert(
            stringify!(assessment).into(),
            serde_json::to_value(assessment)?,
        );
        value.insert(stringify!(request).into(), serde_json::to_value(request)?);
        value.insert(
            stringify!(notification_stack).into(),
            serde_json::to_value(notification_stack)?,
        );
        value.insert(
            stringify!(notifications_read_through).into(),
            serde_json::to_value(notifications_read_through)?,
        );
        value.insert(
            stringify!(person_input_through).into(),
            serde_json::to_value(person_input_through)?,
        );
        value.insert(
            stringify!(assessment_context).into(),
            serde_json::to_value(assessment_context)?,
        );
        value.insert(
            stringify!(retry_assessment).into(),
            serde_json::to_value(retry_assessment)?,
        );
        write_part(tx, "assessment_attention", &value, &mut only_frontier)?;
    }
    if prev.is_none_or(|p| {
        p.review_open != *review_open
            || p.recorded_handbacks != *recorded_handbacks
            || p.locally_reported_finishes != *locally_reported_finishes
            || p.managed_subagent != *managed_subagent
            || p.work_liveness != *work_liveness
            || p.harness_turn_work != *harness_turn_work
            || p.handback_checks != *handback_checks
            || p.trusted_user_inputs != *trusted_user_inputs
            || p.delegated_parent_instructions != *delegated_parent_instructions
            || p.delegated_parent_instructions_omitted != *delegated_parent_instructions_omitted
            || p.prior_guardian_reviews != *prior_guardian_reviews
            || p.goal != *goal
    }) {
        let mut value = Map::new();
        value.insert(
            stringify!(review_open).into(),
            serde_json::to_value(review_open)?,
        );
        value.insert(
            stringify!(recorded_handbacks).into(),
            serde_json::to_value(recorded_handbacks)?,
        );
        value.insert(
            stringify!(locally_reported_finishes).into(),
            serde_json::to_value(locally_reported_finishes)?,
        );
        value.insert(
            stringify!(managed_subagent).into(),
            serde_json::to_value(managed_subagent)?,
        );
        value.insert(
            stringify!(work_liveness).into(),
            serde_json::to_value(work_liveness)?,
        );
        value.insert(
            stringify!(harness_turn_work).into(),
            serde_json::to_value(harness_turn_work)?,
        );
        value.insert(
            stringify!(handback_checks).into(),
            serde_json::to_value(handback_checks)?,
        );
        value.insert(
            stringify!(trusted_user_inputs).into(),
            serde_json::to_value(trusted_user_inputs)?,
        );
        value.insert(
            stringify!(delegated_parent_instructions).into(),
            serde_json::to_value(delegated_parent_instructions)?,
        );
        value.insert(
            stringify!(delegated_parent_instructions_omitted).into(),
            serde_json::to_value(delegated_parent_instructions_omitted)?,
        );
        value.insert(
            stringify!(prior_guardian_reviews).into(),
            serde_json::to_value(prior_guardian_reviews)?,
        );
        value.insert(stringify!(goal).into(), serde_json::to_value(goal)?);
        write_part(tx, "delegation_guardian", &value, &mut only_frontier)?;
    }
    if prev.is_none_or(|p| {
        p.checkpoint_barrier != *checkpoint_barrier
            || p.checkpoint_ready_through != *checkpoint_ready_through
            || p.checkpoint_ready_digest != *checkpoint_ready_digest
            || p.in_place_move_hold != *in_place_move_hold
    }) {
        let mut value = Map::new();
        value.insert(
            stringify!(checkpoint_barrier).into(),
            serde_json::to_value(checkpoint_barrier)?,
        );
        value.insert(
            stringify!(checkpoint_ready_through).into(),
            serde_json::to_value(checkpoint_ready_through)?,
        );
        value.insert(
            stringify!(checkpoint_ready_digest).into(),
            serde_json::to_value(checkpoint_ready_digest)?,
        );
        value.insert(
            stringify!(in_place_move_hold).into(),
            serde_json::to_value(in_place_move_hold)?,
        );
        write_part(tx, "holds", &value, &mut only_frontier)?;
    }
    if prev.is_none_or(|p| {
        p.format_version != *format_version
            || p.command_retention != *command_retention
            || p.initial_command_ids != *initial_command_ids
            || p.legacy_command_retention != *legacy_command_retention
            || p.command_ledger_seal != *command_ledger_seal
            || p.retained_command_receipts != *retained_command_receipts
            || p.cancelled_command_admissions != *cancelled_command_admissions
            || p.mailbox_hook_lease != *mailbox_hook_lease
    }) {
        let mut value = Map::new();
        value.insert(
            stringify!(format_version).into(),
            serde_json::to_value(format_version)?,
        );
        value.insert(
            stringify!(command_retention).into(),
            serde_json::to_value(command_retention)?,
        );
        value.insert(
            stringify!(initial_command_ids).into(),
            serde_json::to_value(initial_command_ids)?,
        );
        value.insert(
            stringify!(legacy_command_retention).into(),
            serde_json::to_value(legacy_command_retention)?,
        );
        value.insert(
            stringify!(command_ledger_seal).into(),
            serde_json::to_value(command_ledger_seal)?,
        );
        value.insert(
            stringify!(retained_command_receipts).into(),
            serde_json::to_value(retained_command_receipts)?,
        );
        value.insert(
            stringify!(cancelled_command_admissions).into(),
            serde_json::to_value(cancelled_command_admissions)?,
        );
        value.insert(
            stringify!(mailbox_hook_lease).into(),
            serde_json::to_value(mailbox_hook_lease)?,
        );
        write_part(tx, "command_meta", &value, &mut only_frontier)?;
    }
    if prev.is_none_or(|p| p.pending_mailbox_events != *pending_mailbox_events) {
        let mut value = Map::new();
        value.insert(
            stringify!(pending_mailbox_events).into(),
            serde_json::to_value(pending_mailbox_events)?,
        );
        write_part(tx, "mailbox_pending", &value, &mut only_frontier)?;
    }
    if prev.is_none_or(|p| {
        p.latest_prompt_accepted_ordinal != *latest_prompt_accepted_ordinal
            || p.activity_turn_started_at_ms != *activity_turn_started_at_ms
            || p.idle_since_ms != *idle_since_ms
            || p.activity_was_idle != *activity_was_idle
            || p.execution != *execution
            || !arc_eq(&p.config_options, config_options)
            || p.modes != *modes
            || !arc_eq(&p.available_commands, available_commands)
            || p.config != *config
            || p.accepted_launch != *accepted_launch
    }) {
        let mut value = Map::new();
        value.insert(
            stringify!(latest_prompt_accepted_ordinal).into(),
            serde_json::to_value(latest_prompt_accepted_ordinal)?,
        );
        value.insert(
            stringify!(activity_turn_started_at_ms).into(),
            serde_json::to_value(activity_turn_started_at_ms)?,
        );
        value.insert(
            stringify!(idle_since_ms).into(),
            serde_json::to_value(idle_since_ms)?,
        );
        value.insert(
            stringify!(activity_was_idle).into(),
            serde_json::to_value(activity_was_idle)?,
        );
        value.insert(
            stringify!(execution).into(),
            serde_json::to_value(execution)?,
        );
        value.insert(
            stringify!(config_options).into(),
            serde_json::to_value(config_options)?,
        );
        value.insert(stringify!(modes).into(), serde_json::to_value(modes)?);
        value.insert(
            stringify!(available_commands).into(),
            serde_json::to_value(available_commands)?,
        );
        value.insert(stringify!(config).into(), serde_json::to_value(config)?);
        value.insert(
            stringify!(accepted_launch).into(),
            serde_json::to_value(accepted_launch)?,
        );
        write_part(tx, "execution_activity", &value, &mut only_frontier)?;
    }

    let commands = sync_pairs(
        tx,
        ("commands", "command_id", "handled_json", "dispatch_json"),
        prev.map(|p| &p.handled_commands),
        handled_commands,
        prev.map(|p| &p.dispatches),
        dispatches,
    )?;
    if commands.upserted {
        only_frontier = false;
    }
    let agents = sync_pairs(
        tx,
        ("native_agents", "agent_id", "agent_json", "replay_json"),
        prev.map(|p| &p.native_agents),
        native_agents,
        prev.and_then(|p| p.native_agent_replay.as_ref()),
        native_agent_replay.as_ref().unwrap_or(&BTreeMap::new()),
    )?;
    if agents.upserted || !agents.deleted.is_empty() {
        only_frontier = false;
    }
    if sync_elicitations(
        tx,
        prev.map(|p| &p.pending_elicitations),
        pending_elicitations,
    )? {
        only_frontier = false;
    }
    if sync_delivered(
        tx,
        prev.map(|p| &p.delivered_mailbox_event_keys),
        delivered_mailbox_event_keys,
    )? {
        only_frontier = false;
    }
    if only_frontier {
        Ok(SnapshotDiff::FrontierOnly {
            deleted_commands: commands.deleted,
        })
    } else {
        Ok(SnapshotDiff::Full)
    }
}

pub(super) fn sync_pairs<A: Serialize + PartialEq, B: Serialize + PartialEq>(
    tx: &Transaction<'_>,
    columns: (&str, &str, &str, &str),
    old_a: Option<&BTreeMap<String, A>>,
    new_a: &BTreeMap<String, A>,
    old_b: Option<&BTreeMap<String, B>>,
    new_b: &BTreeMap<String, B>,
) -> Result<PairSyncResult> {
    let (table, key_col, a_col, b_col) = columns;
    let empty_a = BTreeMap::new();
    let empty_b = BTreeMap::new();
    let old_a = old_a.unwrap_or(&empty_a);
    let old_b = old_b.unwrap_or(&empty_b);
    let mut upserted = false;
    let mut deleted = Vec::new();
    let keys: BTreeSet<_> = old_a
        .keys()
        .chain(old_b.keys())
        .chain(new_a.keys())
        .chain(new_b.keys())
        .collect();
    for key in keys {
        let (a, b) = (new_a.get(key), new_b.get(key));
        let changed_a = old_a.get(key) != a;
        let changed_b = old_b.get(key) != b;
        if !changed_a && !changed_b {
            continue;
        }
        if a.is_none() && b.is_none() {
            tx.execute(&format!("DELETE FROM {table} WHERE {key_col}=?1"), [key])?;
            deleted.push(key.clone());
        } else if old_a.get(key).is_none() && old_b.get(key).is_none() {
            upserted = true;
            tx.execute(
                &format!("INSERT INTO {table}({key_col},{a_col},{b_col}) VALUES(?1,?2,?3)"),
                params![
                    key,
                    a.map(serde_json::to_string).transpose()?,
                    b.map(serde_json::to_string).transpose()?
                ],
            )?;
        } else if !changed_a {
            upserted = true;
            tx.execute(
                &format!("UPDATE {table} SET {b_col}=?2 WHERE {key_col}=?1"),
                params![key, b.map(serde_json::to_string).transpose()?],
            )?;
        } else if !changed_b {
            upserted = true;
            tx.execute(
                &format!("UPDATE {table} SET {a_col}=?2 WHERE {key_col}=?1"),
                params![key, a.map(serde_json::to_string).transpose()?],
            )?;
        } else {
            upserted = true;
            tx.execute(
                &format!(
                    "INSERT OR REPLACE INTO {table}({key_col},{a_col},{b_col}) VALUES(?1,?2,?3)"
                ),
                params![
                    key,
                    a.map(serde_json::to_string).transpose()?,
                    b.map(serde_json::to_string).transpose()?
                ],
            )?;
        }
    }
    Ok(PairSyncResult { upserted, deleted })
}
fn sync_elicitations(
    tx: &Transaction<'_>,
    old: Option<&BTreeMap<String, Option<mj_core::elicitation::ElicitationRequest>>>,
    new: &BTreeMap<String, Option<mj_core::elicitation::ElicitationRequest>>,
) -> Result<bool> {
    let empty = BTreeMap::new();
    let old = old.unwrap_or(&empty);
    let mut changed = false;
    for key in old.keys().chain(new.keys()).collect::<BTreeSet<_>>() {
        if old.get(key) == new.get(key) {
            continue;
        }
        changed = true;
        match new.get(key) {
            None => {
                tx.execute("DELETE FROM elicitations WHERE elicitation_id=?1", [key])?;
            }
            Some(value) => {
                tx.execute("INSERT OR REPLACE INTO elicitations(elicitation_id,request_json) VALUES(?1,?2)",params![key,value.as_ref().map(serde_json::to_string).transpose()?])?;
            }
        }
    }
    Ok(changed)
}
fn sync_delivered(
    tx: &Transaction<'_>,
    old: Option<&BTreeMap<String, u64>>,
    new: &BTreeMap<String, u64>,
) -> Result<bool> {
    let empty = BTreeMap::new();
    let old = old.unwrap_or(&empty);
    let mut changed = false;
    for key in old.keys().chain(new.keys()).collect::<BTreeSet<_>>() {
        if old.get(key) == new.get(key) {
            continue;
        }
        changed = true;
        match new.get(key) {
            None => {
                tx.execute("DELETE FROM mailbox_delivered WHERE event_key=?1", [key])?;
            }
            Some(value) => {
                tx.execute("INSERT OR REPLACE INTO mailbox_delivered(event_key,delivered_ordinal) VALUES(?1,?2)",params![key,value])?;
            }
        }
    }
    Ok(changed)
}

pub(super) fn load_snapshot(conn: &Connection) -> Result<RelaySnapshot> {
    let mut image = Map::new();
    conn.query_row("SELECT store_id,session_id,latest_ordinal,latest_digest,acknowledged_through,acknowledged_digest,recovery_floor_ordinal,recovery_floor_digest FROM meta WHERE id=1", [], |row| {
        let store: Option<String> = row.get(0)?;
        image.insert("store_id".into(), serde_json::json!(store));
        image.insert("session_id".into(), serde_json::json!(row.get::<_,String>(1)?));
        image.insert("latest_ordinal".into(), serde_json::json!(row.get::<_,u64>(2)?));
        image.insert("latest_digest".into(), serde_json::json!(row.get::<_,String>(3)?));
        image.insert("acknowledged_through".into(), serde_json::json!(row.get::<_,u64>(4)?));
        image.insert("acknowledged_digest".into(), serde_json::json!(row.get::<_,String>(5)?));
        image.insert("recovery_floor_ordinal".into(), serde_json::json!(row.get::<_,u64>(6)?));
        image.insert("recovery_floor_digest".into(), serde_json::json!(row.get::<_,String>(7)?));
        Ok(())
    })?;
    let mut stmt = conn.prepare("SELECT part,payload_json FROM state_parts")?;
    let mut rows = stmt.query([])?;
    let mut replay_present = false;
    let mut seen = BTreeSet::new();
    while let Some(row) = rows.next()? {
        let part: String = row.get(0)?;
        let json: String = row.get(1)?;
        anyhow::ensure!(
            PART_NAMES.contains(&part.as_str()),
            "unknown relay state part {part}"
        );
        seen.insert(part.clone());
        let mut fields: Map<String, Value> = serde_json::from_str(&json)?;
        if part == "native_session" {
            replay_present = fields
                .remove("replay_present")
                .and_then(|v| v.as_bool())
                .context("missing replay presence")?;
        }
        anyhow::ensure!(
            fields.keys().all(|key| !image.contains_key(key)),
            "duplicate snapshot field in {part}"
        );
        image.extend(fields);
    }
    anyhow::ensure!(seen.len() == PART_NAMES.len(), "missing relay state part");
    read_pairs(
        conn,
        &mut image,
        "SELECT command_id,handled_json,dispatch_json FROM commands",
        ("handled_commands", "dispatches"),
        true,
    )?;
    read_pairs(
        conn,
        &mut image,
        "SELECT agent_id,agent_json,replay_json FROM native_agents",
        ("native_agents", "native_agent_replay"),
        replay_present,
    )?;
    let mut elic = Map::new();
    let mut stmt = conn.prepare("SELECT elicitation_id,request_json FROM elicitations")?;
    let mut rows = stmt.query([])?;
    while let Some(row) = rows.next()? {
        let key: String = row.get(0)?;
        let value: Option<String> = row.get(1)?;
        elic.insert(
            key,
            match value {
                Some(v) => serde_json::from_str(&v)?,
                None => Value::Null,
            },
        );
    }
    image.insert("pending_elicitations".into(), Value::Object(elic));
    let mut delivered = Map::new();
    let mut stmt = conn.prepare("SELECT event_key,delivered_ordinal FROM mailbox_delivered")?;
    let mut rows = stmt.query([])?;
    while let Some(row) = rows.next()? {
        delivered.insert(row.get(0)?, serde_json::json!(row.get::<_, u64>(1)?));
    }
    image.insert(
        "delivered_mailbox_event_keys".into(),
        Value::Object(delivered),
    );
    let snapshot: RelaySnapshot = serde_json::from_value(Value::Object(image))?;
    let RelaySnapshot {
        review_open: _,
        recorded_handbacks: _,
        locally_reported_finishes: _,
        completed_reply_message: _,
        managed_subagent: _,
        work_liveness: _,
        harness_turn_work: _,
        handback_checks: _,
        latest_prompt_accepted_ordinal: _,
        assessment_questions: _,
        pending_elicitations: _,
        assessment: _,
        request: _,
        notification_stack: _,
        notifications_read_through: _,
        person_input_through: _,
        assessment_context: _,
        trusted_user_inputs: _,
        delegated_parent_instructions: _,
        delegated_parent_instructions_omitted: _,
        prior_guardian_reviews: _,
        turn_completion: _,
        continuation: _,
        steering: _,
        cancel_steer_receivers: _,
        cancelling_prompt_id: _,
        native_agents: _,
        native_agent_replay: _,
        goal: _,
        capacity_retry: _,
        retry_assessment: _,
        activity_turn_started_at_ms: _,
        store_id: _,
        format_version: _,
        idle_since_ms: _,
        activity_was_idle: _,
        session_id: _,
        execution: _,
        latest_ordinal: _,
        latest_digest: _,
        acknowledged_through: _,
        acknowledged_digest: _,
        recovery_floor_ordinal: _,
        recovery_floor_digest: _,
        native_session_id: _,
        native_continuity_lost: _,
        replaced_unused_native_session_id: _,
        native_session_used: _,
        native_use_evidence: _,
        command_retention: _,
        initial_command_ids: _,
        legacy_command_retention: _,
        native_session_opened_ordinal: _,
        restored_native_session_unused: _,
        agent_capabilities: _,
        agent_info: _,
        runtime: _,
        config_options: _,
        modes: _,
        available_commands: _,
        config: _,
        accepted_launch: _,
        active_prompt: _,
        queued_prompts: _,
        pending_prompt_context: _,
        pending_user_shell_contexts: _,
        pending_mailbox_events: _,
        mailbox_hook_lease: _,
        delivered_mailbox_event_keys: _,
        mailbox_prompt_contexts: _,
        quota_interrupted_input: _,
        quota_prompt_contexts: _,
        steered_prompt_contexts: _,
        frozen_prompt_contexts: _,
        active_user_shells: _,
        command_ledger_seal: _,
        checkpoint_barrier: _,
        checkpoint_ready_through: _,
        checkpoint_ready_digest: _,
        harness_turn: _,
        last_harness_turn_started_ordinal: _,
        cancelling_harness_turn: _,
        retained_command_receipts: _,
        cancelled_command_admissions: _,
        handled_commands: _,
        dispatches: _,
        in_place_move_hold: _,
    } = &snapshot;
    Ok(snapshot)
}
fn read_pairs(
    conn: &Connection,
    image: &mut Map<String, Value>,
    sql: &str,
    fields: (&str, &str),
    right_present: bool,
) -> Result<()> {
    let (left, right) = fields;
    let mut a = Map::new();
    let mut b = Map::new();
    let mut stmt = conn.prepare(sql)?;
    let mut rows = stmt.query([])?;
    while let Some(row) = rows.next()? {
        let key: String = row.get(0)?;
        let va: Option<String> = row.get(1)?;
        let vb: Option<String> = row.get(2)?;
        if let Some(v) = va {
            a.insert(key.clone(), serde_json::from_str(&v)?);
        }
        if let Some(v) = vb {
            b.insert(key, serde_json::from_str(&v)?);
        }
    }
    image.insert(left.into(), Value::Object(a));
    image.insert(
        right.into(),
        if right_present {
            Value::Object(b)
        } else {
            Value::Null
        },
    );
    Ok(())
}
