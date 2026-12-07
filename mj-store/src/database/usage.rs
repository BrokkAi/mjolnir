use super::*;
use mj_core::event_outcome::{ApiTurnOutcome, TurnResultKind};
#[cfg(test)]
use mj_core::usage::ProviderCost;
use mj_core::usage::{TokenUsage, UsageScope, pricing};

pub(super) fn record_child_accounting(
    connection: &Connection,
    child: &SubagentRecord,
    category: Option<&str>,
) -> Result<()> {
    // Named columns, so an older writer that omits `category` leaves it NULL
    // and does not clear a value this build already stored.
    connection.execute(
        "INSERT INTO subagent_accounting(
            child_session_id, parent_session_id, task_name, category
        ) VALUES (?1, ?2, ?3, ?4) ON CONFLICT(child_session_id) DO NOTHING",
        params![
            child.child_session_id,
            child.parent_session_id,
            child.task_name,
            category
        ],
    )?;
    let stored: (String, String) = connection.query_row(
        "SELECT parent_session_id, task_name FROM subagent_accounting WHERE child_session_id=?1",
        [&child.child_session_id],
        |row| Ok((row.get(0)?, row.get(1)?)),
    )?;
    ensure!(
        stored == (child.parent_session_id.clone(), child.task_name.clone()),
        "accounting identity changed for child {}",
        child.child_session_id
    );
    Ok(())
}

#[cfg(test)]
pub(super) fn record_turn_selection(
    connection: &Connection,
    session: &str,
    command: &str,
    configuration: &mj_core::state::SessionConfiguration,
) -> Result<()> {
    record_turn_selection_at(connection, session, command, configuration, None)
}

pub(super) fn record_turn_selection_at(
    connection: &Connection,
    session: &str,
    command: &str,
    configuration: &mj_core::state::SessionConfiguration,
    started_at_ms: Option<i64>,
) -> Result<()> {
    let surface =
        mj_core::acp::surface::AcpSessionSurface::from_configuration(&configuration.values);
    // A reviewer's launch settings are the authority for its turn. Its
    // projected configuration can record the model without the effort the
    // harness was started with, so read the registered child's selection as
    // the fallback. The relation still exists while the reviewer runs.
    let stored: Option<(Option<String>, Option<String>)> = connection
        .query_row(
            "SELECT json_extract(record_json, '$.model'),
                    json_extract(record_json, '$.effort')
             FROM subagent_sessions WHERE child_session_id=?1",
            [session],
            |row| Ok((row.get(0)?, row.get(1)?)),
        )
        .optional()?;
    let (stored_model, stored_effort) = stored.unwrap_or_default();
    let model = surface.current_model().map(str::to_owned).or(stored_model);
    let effort = surface
        .current_effort()
        .map(str::to_owned)
        .or(stored_effort);
    // The session's profile at turn start: a later restart can switch it, and
    // destroying a sub-agent deletes its session row. A child copies its
    // accounting category, including NULL from a registration that predates
    // the column. A session with no accounting row is top-level, so it is
    // `primary`. Older writers name columns and leave `category` untouched.
    connection.execute(
        "INSERT INTO session_turn_selections(
            session_id, command_id, model, effort, profile, category, started_at_ms
        ) VALUES (
            ?1, ?2, ?3, ?4,
            (SELECT last_profile FROM sessions WHERE session_id=?1),
            CASE
                WHEN EXISTS (
                    SELECT 1 FROM subagent_accounting WHERE child_session_id=?1
                )
                THEN (
                    SELECT category FROM subagent_accounting WHERE child_session_id=?1
                )
                ELSE 'primary'
            END, ?5
        )
        ON CONFLICT(session_id, command_id) DO NOTHING",
        params![session, command, model, effort, started_at_ms],
    )?;
    Ok(())
}

pub fn load_session_usage(
    session_id: &str,
    after_seq: u64,
    limit: usize,
) -> Result<Option<UsagePage>> {
    load_session_usage_from(&database_path(), session_id, after_seq, limit)
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum LegacyTurnSelectionScan {
    Found {
        session_id: String,
        frontier: i64,
    },
    Continue {
        session_after: String,
        command_after: String,
    },
    Done,
}

/// Scan one bounded primary-key page of `session_turn_selections` for unmatched
/// rows written before revision 182 so daemon shutdown stays interruptible.
pub fn next_legacy_turn_selection_session(
    session_after: &str,
    command_after: Option<&str>,
) -> Result<LegacyTurnSelectionScan> {
    let connection = open_reader(&database_path())?;
    next_legacy_turn_selection_session_with(&connection, session_after, command_after, 256)
}

fn next_legacy_turn_selection_session_with(
    connection: &Connection,
    session_after: &str,
    command_after: Option<&str>,
    limit: usize,
) -> Result<LegacyTurnSelectionScan> {
    let limit = limit.max(1) as i64;
    let rows = match command_after {
        Some(command_after) => {
            let mut query = connection.prepare(
                "SELECT session_id, command_id, started_at_ms
                 FROM session_turn_selections
                 WHERE (session_id, command_id) > (?1, ?2)
                 ORDER BY session_id, command_id
                 LIMIT ?3",
            )?;
            query
                .query_map(params![session_after, command_after, limit], |row| {
                    Ok((
                        row.get::<_, String>(0)?,
                        row.get::<_, String>(1)?,
                        row.get::<_, Option<i64>>(2)?,
                    ))
                })?
                .collect::<rusqlite::Result<Vec<_>>>()?
        }
        None => {
            let mut query = connection.prepare(
                "SELECT session_id, command_id, started_at_ms
                 FROM session_turn_selections
                 WHERE session_id > ?1
                 ORDER BY session_id, command_id
                 LIMIT ?2",
            )?;
            query
                .query_map(params![session_after, limit], |row| {
                    Ok((
                        row.get::<_, String>(0)?,
                        row.get::<_, String>(1)?,
                        row.get::<_, Option<i64>>(2)?,
                    ))
                })?
                .collect::<rusqlite::Result<Vec<_>>>()?
        }
    };
    for (session_id, command_id, started_at_ms) in &rows {
        if started_at_ms.is_some() {
            continue;
        }
        let has_usage: bool = connection.query_row(
            "SELECT EXISTS(SELECT 1 FROM session_turn_usage WHERE session_id=?1 AND command_id=?2)",
            params![session_id, command_id],
            |row| row.get(0),
        )?;
        if !has_usage {
            let frontier: i64 = connection.query_row(
                "SELECT COALESCE((SELECT MAX(seq) FROM api_events WHERE session_id=?1), 0)",
                [session_id],
                |row| row.get(0),
            )?;
            return Ok(LegacyTurnSelectionScan::Found {
                session_id: session_id.clone(),
                frontier,
            });
        }
    }
    if (rows.len() as i64) < limit {
        return Ok(LegacyTurnSelectionScan::Done);
    }
    let Some((last_session, last_command, _)) = rows.last() else {
        return Ok(LegacyTurnSelectionScan::Done);
    };
    Ok(LegacyTurnSelectionScan::Continue {
        session_after: last_session.clone(),
        command_after: last_command.clone(),
    })
}

/// Reconcile one bounded page of retained events, committing before the next page.
pub fn reconcile_legacy_turn_selections_batch(
    session: &str,
    after: i64,
    frontier: i64,
) -> Result<Option<i64>> {
    let session = session.to_owned();
    submit_database_write("reconcile legacy turn selections", move |connection| {
        reconcile_legacy_turn_selections_with(connection, &session, after, frontier)
    })
}

fn reconcile_legacy_turn_selections_with(
    connection: &mut Connection,
    session: &str,
    after: i64,
    frontier: i64,
) -> Result<Option<i64>> {
    let tx = connection.transaction()?;
    let events = {
        let mut query = tx.prepare(
            "SELECT seq, CASE WHEN json_extract(body, '$.type')='turn_started' THEN body END
             FROM api_events WHERE session_id=?1 AND seq>?2 AND seq<=?3 ORDER BY seq LIMIT 128",
        )?;
        query
            .query_map(params![session, after, frontier], |row| {
                Ok((row.get::<_, i64>(0)?, row.get::<_, Option<String>>(1)?))
            })?
            .collect::<rusqlite::Result<Vec<_>>>()?
    };
    for (_, body) in &events {
        let Some(body) = body else { continue };
        let event: ApiEventData = serde_json::from_str(body)?;
        if let ApiEventData::TurnStarted { turn } = event {
            if turn.steered_into.is_some() {
                tx.execute("DELETE FROM session_turn_selections WHERE session_id=?1 AND command_id=?2 AND started_at_ms IS NULL AND NOT EXISTS (SELECT 1 FROM session_turn_usage u WHERE u.session_id=?1 AND u.command_id=?2)", params![session, turn.command_id])?;
            } else {
                tx.execute("UPDATE session_turn_selections SET started_at_ms=?3 WHERE session_id=?1 AND command_id=?2 AND started_at_ms IS NULL AND NOT EXISTS (SELECT 1 FROM session_turn_usage u WHERE u.session_id=?1 AND u.command_id=?2)", params![session, turn.command_id, turn.started_at_ms])?;
            }
        }
    }
    let next = events.last().map(|(seq, _)| *seq);
    tx.commit()?;
    Ok(next)
}

fn context_exists(connection: &Connection, session: &str) -> Result<bool> {
    Ok(connection.query_row(
        "SELECT EXISTS(SELECT 1 FROM session_contexts WHERE session_id=?1)",
        [session],
        |row| row.get(0),
    )?)
}

fn load_session_usage_from(
    path: &Path,
    session_id: &str,
    after_seq: u64,
    limit: usize,
) -> Result<Option<UsagePage>> {
    let mut connection = open_reader(path)?;
    let tx = connection.transaction()?;
    if !context_exists(&tx, session_id)? {
        return Ok(None);
    }
    let latest_seq: u64 = tx.query_row(
        "SELECT COALESCE(MAX(completed_ordinal), 0) FROM session_turn_usage WHERE session_id=?1",
        [session_id],
        |row| row.get(0),
    )?;
    let mut statement = tx.prepare("SELECT body FROM session_turn_usage WHERE session_id=?1 AND completed_ordinal > ?2 ORDER BY completed_ordinal LIMIT ?3")?;
    let turns = statement
        .query_map(
            params![session_id, after_seq, limit.clamp(1, 1000) as i64],
            |row| row.get::<_, String>(0),
        )?
        .map(|row| deserialize_turn_outcome(&row?))
        .collect::<Result<Vec<_>>>()?;
    let mut turn_selections = BTreeMap::new();
    for turn in &turns {
        turn_selections.insert(
            turn.command_id.clone(),
            selection_for(&tx, session_id, &turn.command_id)?,
        );
    }
    let summary = session_summary(&tx, session_id)?;
    Ok(Some(UsagePage {
        session_id: session_id.into(),
        next_after_seq: turns
            .last()
            .map_or(latest_seq.max(after_seq), |turn| turn.completed_ordinal),
        latest_seq,
        turns,
        totals: summary.totals,
        coverage: summary.coverage,
        provider_session_cost: summary.provider_session_cost,
        turn_cost_usd_ticks: summary.turn_cost_usd_ticks,
        turn_selections,
        by_model: summary.by_model,
    }))
}

fn selection_for(connection: &Connection, session: &str, command: &str) -> Result<UsageSelection> {
    Ok(connection.query_row("SELECT model, effort FROM session_turn_selections WHERE session_id=?1 AND command_id=?2",
        params![session, command], |row| Ok(UsageSelection { model: row.get(0)?, effort: row.get(1)? })).optional()?.unwrap_or_default())
}

/// The profile and model selected when a turn started, if its selection row
/// has committed. A same-page failure can precede that row's projection
/// commit, so the profile falls back to the session while the model stays absent.
pub fn load_session_turn_profile_model(
    session: &str,
    command: &str,
) -> Result<Option<(String, Option<String>)>> {
    let connection = open_reader(&database_path())?;
    Ok(connection
        .query_row(
            "SELECT COALESCE(t.profile, s.last_profile), t.model FROM sessions s
             LEFT JOIN session_turn_selections t ON t.session_id=s.session_id AND t.command_id=?2
             WHERE s.session_id=?1",
            params![session, command],
            |row| Ok((row.get(0)?, row.get(1)?)),
        )
        .optional()?)
}

/// The accounting category recorded for a child session at registration
/// (`subtle`, `straightforward`, `oracle`, ...). A child registered by an older
/// writer has no accounting category, so its latest recorded turn selection
/// answers instead; `None` when neither exists.
pub fn load_subagent_category(child_session_id: &str) -> Result<Option<String>> {
    let connection = open_reader(&database_path())?;
    Ok(connection
        .query_row(
            "SELECT COALESCE(
                 (SELECT category FROM subagent_accounting WHERE child_session_id=?1),
                 (SELECT category FROM session_turn_selections
                  WHERE session_id=?1 AND category IS NOT NULL
                  ORDER BY rowid DESC LIMIT 1)
             )",
            [child_session_id],
            |row| row.get::<_, Option<String>>(0),
        )
        .optional()?
        .flatten())
}

/// The recorded turn profile and the session's current profile from one snapshot.
pub fn load_session_turn_profile_current(
    session: &str,
    command: &str,
) -> Result<Option<(String, String)>> {
    let connection = open_reader(&database_path())?;
    Ok(connection
        .query_row(
            "SELECT COALESCE(t.profile, s.last_profile), s.last_profile FROM sessions s
         LEFT JOIN session_turn_selections t ON t.session_id=s.session_id AND t.command_id=?2
         WHERE s.session_id=?1",
            params![session, command],
            |row| Ok((row.get(0)?, row.get(1)?)),
        )
        .optional()?)
}

fn counters(usage: &TokenUsage) -> BTreeMap<String, u64> {
    let mut values = BTreeMap::from([
        ("total_tokens".into(), usage.total_tokens),
        ("input_tokens".into(), usage.input_tokens),
        ("output_tokens".into(), usage.output_tokens),
    ]);
    for (name, value) in [
        ("thought_tokens", usage.thought_tokens),
        ("cached_read_tokens", usage.cached_read_tokens),
        ("cached_write_tokens", usage.cached_write_tokens),
    ] {
        if let Some(value) = value {
            values.insert(name.into(), value);
        }
    }
    values
}

pub(super) fn estimate_model_cost(
    usage: &TokenUsage,
    model: Option<&str>,
    totals: &BTreeMap<String, UsageCounterTotal>,
) -> Result<Option<u64>> {
    // An unattributed cache counter is unknown, not zero.
    if (usage.cached_read_tokens.is_some() && !totals.contains_key("cached_read_tokens"))
        || (usage.cached_write_tokens.is_some() && !totals.contains_key("cached_write_tokens"))
    {
        return Ok(None);
    }
    pricing::estimate(model, totals)
}

fn add_counters(
    totals: &mut BTreeMap<String, UsageCounterTotal>,
    values: &BTreeMap<String, u64>,
) -> Result<()> {
    for (name, tokens) in values {
        let total = totals.entry(name.clone()).or_insert(UsageCounterTotal {
            tokens: 0,
            reported_turns: 0,
        });
        total.tokens = total
            .tokens
            .checked_add(*tokens)
            .context("usage token total overflow")?;
        total.reported_turns = total
            .reported_turns
            .checked_add(1)
            .context("usage turn total overflow")?;
    }
    Ok(())
}

/// Attribute each counter once. Partial or inconsistent breakdowns retain an
/// unknown remainder instead of assigning it to the configured model.
pub(super) fn attribute(
    usage: &TokenUsage,
    selected: UsageSelection,
    groups: &mut BTreeMap<UsageSelection, BTreeMap<String, UsageCounterTotal>>,
) -> Result<()> {
    let values = counters(usage);
    let breakdown = usage
        .provider_details
        .as_ref()
        .map(|details| &details.model_usage)
        .filter(|models| !models.is_empty());
    let Some(models) = breakdown else {
        return add_counters(groups.entry(selected).or_default(), &values);
    };
    let mut assigned: BTreeMap<UsageSelection, BTreeMap<String, u64>> = BTreeMap::new();
    for (counter, total) in values {
        let parts = models
            .iter()
            .map(|(model, report)| (model, report.scope, counters(report).get(&counter).copied()))
            .collect::<Vec<_>>();
        let sum = parts.iter().try_fold(0u64, |sum, (_, scope, count)| {
            if *scope != UsageScope::Turn {
                return None;
            }
            sum.checked_add((*count)?)
        });
        if let Some(sum) = sum.filter(|sum| *sum <= total) {
            for (model, _, count) in parts {
                let selection = UsageSelection {
                    model: Some(model.clone()),
                    effort: (selected.model.as_ref() == Some(model))
                        .then(|| selected.effort.clone())
                        .flatten(),
                };
                assigned
                    .entry(selection)
                    .or_default()
                    .insert(counter.clone(), count.expect("validated counter"));
            }
            if sum < total {
                assigned
                    .entry(UsageSelection::default())
                    .or_default()
                    .insert(counter, total - sum);
            }
        } else {
            assigned
                .entry(UsageSelection::default())
                .or_default()
                .insert(counter, total);
        }
    }
    for (selection, values) in assigned {
        add_counters(groups.entry(selection).or_default(), &values)?;
    }
    Ok(())
}

fn attributed_turn_cost_ticks(usage: &TokenUsage, selected: UsageSelection) -> Result<Option<u64>> {
    let mut attributed = BTreeMap::new();
    attribute(usage, selected, &mut attributed)?;
    let mut sum = 0u64;
    let mut known = !attributed.is_empty();
    for (selection, totals) in attributed {
        if let Some(part) = estimate_model_cost(usage, selection.model.as_deref(), &totals)? {
            sum = sum.checked_add(part).context("turn cost overflow")?;
        } else {
            known = false;
        }
    }
    Ok(known.then_some(sum))
}

fn session_summary(connection: &Connection, session: &str) -> Result<UsageSummary> {
    let mut summary = UsageSummary::default();
    let mut groups = BTreeMap::new();
    let mut statement = connection.prepare("SELECT u.body, s.model, s.effort FROM session_turn_usage u
        LEFT JOIN session_turn_selections s USING(session_id, command_id) WHERE u.session_id=?1 ORDER BY u.completed_ordinal")?;
    let rows = statement.query_map([session], |row| {
        Ok((
            row.get::<_, String>(0)?,
            UsageSelection {
                model: row.get(1)?,
                effort: row.get(2)?,
            },
        ))
    })?;
    for row in rows {
        let (body, selection) = row?;
        let turn = deserialize_turn_outcome(&body)?;
        summary.coverage.recorded_turns += 1;
        match turn.usage {
            Some(usage) if usage.scope == UsageScope::Turn => {
                summary.coverage.full_turn_reports += 1;
                add_counters(&mut summary.totals, &counters(&usage))?;
                let provider_cost = usage
                    .provider_details
                    .as_ref()
                    .and_then(|details| details.cost.as_ref().filter(|cost| !cost.is_partial));
                let estimated = if provider_cost.is_none() {
                    attributed_turn_cost_ticks(&usage, selection.clone())?
                } else {
                    None
                };
                let cost = if let Some(cost) = provider_cost {
                    summary.coverage.provider_cost_turns += 1;
                    Some(cost.usd_ticks)
                } else if let Some(cost) = estimated {
                    summary.coverage.estimated_cost_turns += 1;
                    Some(cost)
                } else {
                    summary.coverage.missing_cost_turns += 1;
                    None
                };
                if let Some(cost) = cost {
                    summary.turn_cost_usd_ticks = summary
                        .turn_cost_usd_ticks
                        .checked_add(cost)
                        .context("turn cost overflow")?;
                }
                attribute(&usage, selection, &mut groups)?;
            }
            Some(usage) if usage.scope == UsageScope::LastRequest => {
                summary.coverage.last_request_reports += 1
            }
            Some(_) => summary.coverage.unspecified_reports += 1,
            None => summary.coverage.missing_reports += 1,
        }
    }
    let unmatched = connection.prepare("SELECT command_id, started_at_ms FROM session_turn_selections s
        WHERE session_id=?1 AND NOT EXISTS(SELECT 1 FROM session_turn_usage u WHERE u.session_id=s.session_id AND u.command_id=s.command_id)")?
        .query_map([session], |row| Ok((row.get::<_, String>(0)?, row.get::<_, Option<i64>>(1)?)))?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    let mut legacy = BTreeSet::new();
    for (command, started_at_ms) in unmatched {
        if started_at_ms.is_some() {
            summary.coverage.unfinished_turns += 1;
        } else {
            legacy.insert(command);
        }
    }
    if !legacy.is_empty() {
        let active: Option<String> = connection.query_row(
            "SELECT COALESCE(json_extract(active_turn_json, '$.steered_into'), json_extract(active_turn_json, '$.command_id')) FROM materialized_sessions WHERE session_id=?1",
            [session], |row| row.get(0),
        ).optional()?.flatten();
        if let Some(active) = active
            && legacy.remove(&active)
        {
            summary.coverage.unfinished_turns += 1;
        }
    }
    if !legacy.is_empty() {
        let mut steered = connection.prepare(
            "SELECT json_extract(body, '$.data.turn.command_id') FROM api_events
            WHERE session_id=?1 AND json_extract(body, '$.type')='turn_started'
              AND json_extract(body, '$.data.turn.steered_into') IS NOT NULL",
        )?;
        for command in steered.query_map([session], |row| row.get::<_, String>(0))? {
            legacy.remove(&command?);
        }
    }
    summary.coverage.unfinished_turns += legacy.len() as u64;
    summary.by_model = groups
        .into_iter()
        .map(|(selection, totals)| UsageModelTotal { selection, totals })
        .collect();
    let cost: Option<String> = connection
        .query_row(
            "SELECT body FROM session_provider_cost WHERE session_id=?1",
            [session],
            |row| row.get(0),
        )
        .optional()?;
    summary.provider_session_cost = cost.map(|body| serde_json::from_str(&body)).transpose()?;
    Ok(summary)
}

pub fn load_usage_tree(parent: &str) -> Result<Option<UsageTree>> {
    load_usage_tree_from(&database_path(), parent)
}

fn load_usage_tree_from(path: &Path, parent: &str) -> Result<Option<UsageTree>> {
    let mut connection = open_reader(path)?;
    let tx = connection.transaction()?;
    if !context_exists(&tx, parent)? {
        return Ok(None);
    }
    let mut statement = tx.prepare("WITH RECURSIVE tree(id) AS (
        SELECT ?1 UNION SELECT a.child_session_id FROM subagent_accounting a JOIN tree t ON a.parent_session_id=t.id)
        SELECT t.id, a.parent_session_id, a.task_name, EXISTS(SELECT 1 FROM sessions s WHERE s.session_id=t.id)
        FROM tree t LEFT JOIN subagent_accounting a ON a.child_session_id=t.id ORDER BY t.id")?;
    let identities = statement
        .query_map([parent], |row| {
            Ok((
                row.get::<_, String>(0)?,
                row.get::<_, Option<String>>(1)?,
                row.get::<_, Option<String>>(2)?,
                row.get::<_, bool>(3)?,
            ))
        })?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    let mut summary = UsageSummary::default();
    let mut groups: BTreeMap<UsageSelection, BTreeMap<String, UsageCounterTotal>> = BTreeMap::new();
    let mut sessions = Vec::new();
    for (session_id, parent_session_id, task_name, operational_session_present) in identities {
        let member = session_summary(&tx, &session_id)?;
        merge_summary(&mut summary, &member)?;
        for group in &member.by_model {
            merge_totals(
                groups.entry(group.selection.clone()).or_default(),
                &group.totals,
            )?;
        }
        sessions.push(UsageTreeSession {
            session_id,
            parent_session_id,
            task_name,
            operational_session_present,
            summary: member,
        });
    }
    summary.by_model = groups
        .into_iter()
        .map(|(selection, totals)| UsageModelTotal { selection, totals })
        .collect();
    Ok(Some(UsageTree {
        parent_session_id: parent.into(),
        sessions,
        summary,
    }))
}

pub(super) fn merge_totals(
    target: &mut BTreeMap<String, UsageCounterTotal>,
    source: &BTreeMap<String, UsageCounterTotal>,
) -> Result<()> {
    for (name, value) in source {
        let total = target.entry(name.clone()).or_insert(UsageCounterTotal {
            tokens: 0,
            reported_turns: 0,
        });
        total.tokens = total
            .tokens
            .checked_add(value.tokens)
            .context("usage tree token overflow")?;
        total.reported_turns = total
            .reported_turns
            .checked_add(value.reported_turns)
            .context("usage tree turn overflow")?;
    }
    Ok(())
}

fn merge_summary(target: &mut UsageSummary, source: &UsageSummary) -> Result<()> {
    merge_totals(&mut target.totals, &source.totals)?;
    target.turn_cost_usd_ticks = target
        .turn_cost_usd_ticks
        .checked_add(source.turn_cost_usd_ticks)
        .context("usage tree cost overflow")?;
    let a = &mut target.coverage;
    let b = &source.coverage;
    for (target, value) in [
        (&mut a.recorded_turns, b.recorded_turns),
        (&mut a.full_turn_reports, b.full_turn_reports),
        (&mut a.last_request_reports, b.last_request_reports),
        (&mut a.unspecified_reports, b.unspecified_reports),
        (&mut a.missing_reports, b.missing_reports),
        (&mut a.unfinished_turns, b.unfinished_turns),
        (&mut a.provider_cost_turns, b.provider_cost_turns),
        (&mut a.estimated_cost_turns, b.estimated_cost_turns),
        (&mut a.missing_cost_turns, b.missing_cost_turns),
    ] {
        *target = target
            .checked_add(value)
            .context("usage coverage overflow")?;
    }
    Ok(())
}

/// One durable session placement loaded from SQLite for quota reservation
/// accounting.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct RecentPlacementRow {
    pub session_id: String,
    pub profile_id: String,
    pub category: String,
    pub model: Option<String>,
    pub effort: Option<String>,
    pub created_at_epoch_seconds: i64,
}

/// Locally observed category burn statistics from completed sessions.
#[derive(Debug, Clone, PartialEq)]
pub struct CategoryBurnObservation {
    pub mean_api_usd: f64,
    pub p90_duration_hours: f64,
    pub sample_count: usize,
}

const OBSERVED_CATEGORIES: &[&str] = &[
    "straightforward",
    "subtle",
    "reviewer",
    "brief_writer",
    "oracle",
    "orchestrator",
    "primary",
];

pub fn canonical_observed_category(category: &str) -> Option<&'static str> {
    let category = category.trim();
    if category.eq_ignore_ascii_case("supervisor") {
        return Some("orchestrator");
    }
    OBSERVED_CATEGORIES
        .iter()
        .copied()
        .find(|observed| observed.eq_ignore_ascii_case(category))
}

#[derive(Debug, Clone, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub struct CellCostKey {
    pub category: String,
    pub model: String,
    pub effort: Option<String>,
}

#[derive(Debug, Clone, PartialEq)]
pub struct CellCostObservation {
    pub total_api_usd: f64,
    pub sample_count: usize,
}

fn turn_cost_ticks(usage: &TokenUsage, model: Option<&str>) -> Result<Option<u64>> {
    if usage.scope != UsageScope::Turn {
        return Ok(None);
    }
    if let Some(cost) = usage
        .provider_details
        .as_ref()
        .and_then(|d| d.cost.as_ref())
        && !cost.is_partial
    {
        return Ok(Some(cost.usd_ticks));
    }
    attributed_turn_cost_ticks(
        usage,
        UsageSelection {
            model: model.map(str::to_owned),
            effort: None,
        },
    )
}

pub fn load_cell_cost_observations(
    max_per_cell: usize,
) -> Result<BTreeMap<CellCostKey, CellCostObservation>> {
    load_cell_cost_observations_from(&database_path(), max_per_cell)
}

pub fn load_cell_cost_observations_from(
    path: &Path,
    max_per_cell: usize,
) -> Result<BTreeMap<CellCostKey, CellCostObservation>> {
    if max_per_cell == 0 {
        return Ok(BTreeMap::new());
    }
    let connection = open_reader(path)?;
    cell_cost_observations(&connection, max_per_cell)
}

fn cell_cost_observations(
    connection: &Connection,
    max_per_cell: usize,
) -> Result<BTreeMap<CellCostKey, CellCostObservation>> {
    let mut sessions = connection.prepare(
        "WITH categorized AS MATERIALIZED (
            SELECT DISTINCT session_id FROM session_turn_selections WHERE category IS NOT NULL
         )
         SELECT c.session_id FROM categorized c
         LEFT JOIN sessions s ON s.session_id = c.session_id
         JOIN session_contexts sc ON sc.session_id = c.session_id
         WHERE s.session_id IS NULL OR s.state IN ('stopped', 'error', 'lost')
         ORDER BY sc.created_at DESC, c.session_id DESC",
    )?;
    let mut selections = connection.prepare(
        "SELECT category, model, effort FROM session_turn_selections WHERE session_id = ?1",
    )?;
    let mut turns =
        connection.prepare("SELECT body FROM session_turn_usage WHERE session_id = ?1")?;
    let mut results = BTreeMap::<CellCostKey, CellCostObservation>::new();
    'sessions: for session_id in sessions.query_map([], |row| row.get::<_, String>(0))? {
        let session_id = session_id?;
        let mut categories = BTreeSet::new();
        let mut models = BTreeSet::new();
        let mut efforts = BTreeSet::new();
        let mut rows = selections.query([&session_id])?;
        while let Some(row) = rows.next()? {
            let category: Option<String> = row.get(0)?;
            let model: Option<String> = row.get(1)?;
            let effort: Option<String> = row.get(2)?;
            categories.extend(category.as_deref().and_then(canonical_observed_category));
            models.extend(
                model
                    .as_deref()
                    .map(str::trim)
                    .map(pricing::normalize_model)
                    .filter(|model| !model.is_empty()),
            );
            efforts.extend(
                effort
                    .as_deref()
                    .map(str::trim)
                    .filter(|effort| !effort.is_empty())
                    .map(str::to_ascii_lowercase),
            );
        }
        if categories.is_empty() || models.len() != 1 || efforts.len() > 1 {
            continue;
        }
        let model = models.pop_first().expect("one normalized model");
        let effort = efforts.pop_first();
        let needing_keys: Vec<_> = categories
            .into_iter()
            .map(|category| CellCostKey {
                category: category.to_owned(),
                model: model.clone(),
                effort: effort.clone(),
            })
            .filter(|key| {
                results
                    .get(key)
                    .is_none_or(|obs| obs.sample_count < max_per_cell)
            })
            .collect();
        if needing_keys.is_empty() {
            continue;
        }

        let mut session_ticks: Option<u64> = None;
        for body in turns.query_map([&session_id], |row| row.get::<_, String>(0))? {
            let Ok(outcome) = serde_json::from_str::<ApiTurnOutcome>(&body?) else {
                continue 'sessions;
            };
            let Some(usage) = outcome.usage.as_ref() else {
                if outcome.outcome.kind == TurnResultKind::Completed {
                    continue 'sessions;
                }
                // A quota interruption can have no usage of its own.
                continue;
            };
            let Ok(Some(ticks)) = turn_cost_ticks(usage, Some(&model)) else {
                continue 'sessions;
            };
            session_ticks = Some(session_ticks.unwrap_or(0).saturating_add(ticks));
        }
        if let Some(ticks) = session_ticks {
            let session_usd = ticks as f64 / mj_core::usage::USD_TICKS_PER_DOLLAR as f64;
            for key in needing_keys {
                let entry = results.entry(key).or_insert(CellCostObservation {
                    total_api_usd: 0.0,
                    sample_count: 0,
                });
                entry.total_api_usd += session_usd;
                entry.sample_count += 1;
            }
        }
    }
    Ok(results)
}

/// Load session placements created at or after `since_epoch_seconds` from
/// `sessions` + `session_contexts` + `subagent_accounting`.
pub fn load_recent_placements_since(since_epoch_seconds: i64) -> Result<Vec<RecentPlacementRow>> {
    load_recent_placements_since_from(&database_path(), since_epoch_seconds)
}

pub fn load_recent_placements_since_from(
    path: &Path,
    since_epoch_seconds: i64,
) -> Result<Vec<RecentPlacementRow>> {
    let connection = open_reader(path)?;
    recent_placements_since(&connection, since_epoch_seconds)
}

fn recent_placements_since(
    connection: &Connection,
    since_epoch_seconds: i64,
) -> Result<Vec<RecentPlacementRow>> {
    let since_rfc3339 = chrono::DateTime::from_timestamp(since_epoch_seconds, 0)
        .unwrap_or(chrono::DateTime::UNIX_EPOCH)
        .to_rfc3339_opts(chrono::SecondsFormat::Secs, true);
    let mut stmt = connection.prepare(
        "SELECT
            sc.session_id,
            COALESCE(s.last_profile, sc.profile_id),
            COALESCE(sa.category, 'primary'),
            sc.created_at,
            sts.model,
            sts.effort
         FROM session_contexts sc
         LEFT JOIN sessions s ON s.session_id = sc.session_id
         LEFT JOIN subagent_accounting sa ON sa.child_session_id = sc.session_id
         LEFT JOIN session_turn_selections sts ON sts.rowid = (
             SELECT rowid FROM session_turn_selections
             WHERE session_id = sc.session_id AND model IS NOT NULL
             ORDER BY rowid DESC LIMIT 1
         )
         WHERE sc.created_at >= ?1
           AND COALESCE(s.last_profile, sc.profile_id) IS NOT NULL
         ORDER BY sc.created_at ASC",
    )?;
    let rows = stmt
        .query_map([since_rfc3339], |row| {
            Ok((
                row.get::<_, String>(0)?,
                row.get::<_, String>(1)?,
                row.get::<_, String>(2)?,
                row.get::<_, String>(3)?,
                row.get(4)?,
                row.get(5)?,
            ))
        })?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    let mut placements = Vec::with_capacity(rows.len());
    for (session_id, profile_id, category, created_at, model, effort) in rows {
        let Ok(parsed) = chrono::DateTime::parse_from_rfc3339(&created_at) else {
            continue;
        };
        let ts = parsed.timestamp();
        if ts >= since_epoch_seconds {
            placements.push(RecentPlacementRow {
                session_id,
                profile_id,
                category,
                model,
                effort,
                created_at_epoch_seconds: ts,
            });
        }
    }
    Ok(placements)
}

/// One hour of completed-turn demand for one role on one profile and model,
/// aggregated from `session_turn_usage` for weekly cross-role reserve planning.
#[derive(Debug, Clone, PartialEq)]
pub struct HourlyRoleDemandBucket {
    pub hour_start_ms: i64,
    /// The turn's profile: `COALESCE(s.profile, sess.last_profile)`, so a turn
    /// whose selection predates the profile column still attributes to the
    /// session's last profile. `None` when both are missing.
    pub profile_id: Option<String>,
    pub role: String,
    pub model: Option<String>,
    /// Populated only for `primary` and `orchestrator` turns so active
    /// legacy-pinned sessions can be partitioned at solve time without
    /// inflating ephemeral child bucket cardinality.
    pub pinned_session_id: Option<String>,
    pub priced_usd: f64,
    pub priced_turns: u64,
    pub unpriced_turns: u64,
}

// Match the expression indexed by `session_turn_usage_completed_time`
// (migration 125) exactly so the time window reads as an index range scan.
const HOURLY_ROLE_DEMAND_SQL: &str = "SELECT u.session_id, u.body, s.model, s.effort,
            COALESCE(s.profile, sess.last_profile), COALESCE(s.category, a.category),
            a.kind, a.child_session_id IS NOT NULL
    FROM session_turn_usage u
    LEFT JOIN session_turn_selections s USING(session_id, command_id)
    LEFT JOIN subagent_accounting a ON a.child_session_id=u.session_id
    LEFT JOIN sessions sess ON sess.session_id=u.session_id
    WHERE json_extract(u.body, '$.completed_at_ms') >= ?1
    AND json_extract(u.body, '$.completed_at_ms') <= ?2";

/// The canonical demand role of one completed turn, mirroring the usage
/// report's category-first precedence and `canonical_observed_category`'s
/// spelling. A child with no known category or kind is a `subagent`; a root
/// session's turn is `primary`.
fn hourly_demand_role(is_child: bool, category: Option<&str>, kind: Option<&str>) -> &'static str {
    if let Some(role) = category.and_then(canonical_observed_category) {
        return role;
    }
    if !is_child {
        return "primary";
    }
    match kind {
        Some("oracle") => "oracle",
        Some("reviewer") => "reviewer",
        _ => "subagent",
    }
}

/// Load every completed turn in `[since_ms, until_ms]`, aggregated into hourly
/// role demand buckets by `(hour, profile, role, model, pinned_session_id)`.
pub fn load_hourly_role_demand_buckets(
    since_ms: i64,
    until_ms: i64,
    catalogs: &mj_core::usage::model_catalog::ModelCatalogs,
) -> Result<Vec<HourlyRoleDemandBucket>> {
    load_hourly_role_demand_buckets_from(&database_path(), since_ms, until_ms, catalogs)
}

pub fn load_hourly_role_demand_buckets_from(
    path: &Path,
    since_ms: i64,
    until_ms: i64,
    catalogs: &mj_core::usage::model_catalog::ModelCatalogs,
) -> Result<Vec<HourlyRoleDemandBucket>> {
    let connection = open_reader(path)?;
    hourly_role_demand_buckets(&connection, since_ms, until_ms, catalogs)
}

fn hourly_role_demand_buckets(
    connection: &Connection,
    since_ms: i64,
    until_ms: i64,
    catalogs: &mj_core::usage::model_catalog::ModelCatalogs,
) -> Result<Vec<HourlyRoleDemandBucket>> {
    #[derive(Default)]
    struct Accum {
        priced_ticks: u64,
        priced_turns: u64,
        unpriced_turns: u64,
    }
    type DemandKey = (
        i64,
        Option<String>,
        &'static str,
        Option<String>,
        Option<String>,
    );
    let mut buckets: BTreeMap<DemandKey, Accum> = BTreeMap::new();
    let mut statement = connection.prepare(HOURLY_ROLE_DEMAND_SQL)?;
    let rows = statement.query_map(params![since_ms, until_ms], |row| {
        Ok((
            row.get::<_, String>(0)?,
            row.get::<_, String>(1)?,
            UsageSelection {
                model: row.get(2)?,
                effort: row.get(3)?,
            },
            row.get::<_, Option<String>>(4)?,
            row.get::<_, Option<String>>(5)?,
            row.get::<_, Option<String>>(6)?,
            row.get::<_, bool>(7)?,
        ))
    })?;
    for row in rows {
        let (session_id, body, selection, profile_id, category, kind, is_child) = row?;
        let turn = deserialize_turn_outcome(&body)?;
        let role = hourly_demand_role(is_child, category.as_deref(), kind.as_deref());
        let model = selection
            .model
            .clone()
            .map(|model| catalogs.priced_model(profile_id.as_deref(), model));
        let pinned_session_id =
            matches!(role, "primary" | "orchestrator").then_some(session_id.clone());
        let key = (
            mj_core::usage::hour_start_ms(turn.completed_at_ms),
            profile_id.clone(),
            role,
            model,
            pinned_session_id,
        );
        let accum = buckets.entry(key).or_default();
        let priced = match turn.usage {
            Some(usage) if usage.scope == UsageScope::Turn => {
                let mut attributed = BTreeMap::new();
                attribute(&usage, selection, &mut attributed)?;
                let mut sum = 0u64;
                let mut known = !attributed.is_empty();
                for (attributed_selection, totals) in &attributed {
                    let attributed_model = attributed_selection
                        .model
                        .clone()
                        .map(|model| catalogs.priced_model(profile_id.as_deref(), model));
                    match estimate_model_cost(&usage, attributed_model.as_deref(), totals)? {
                        Some(part) => {
                            sum = sum
                                .checked_add(part)
                                .context("hourly demand cost overflow")?
                        }
                        None => known = false,
                    }
                }
                known.then_some(sum)
            }
            _ => None,
        };
        match priced {
            Some(ticks) => {
                accum.priced_ticks = accum
                    .priced_ticks
                    .checked_add(ticks)
                    .context("hourly demand cost overflow")?;
                accum.priced_turns += 1;
            }
            None => accum.unpriced_turns += 1,
        }
    }
    Ok(buckets
        .into_iter()
        .map(
            |((hour_start_ms, profile_id, role, model, pinned_session_id), accum)| {
                HourlyRoleDemandBucket {
                    hour_start_ms,
                    profile_id,
                    role: role.into(),
                    model,
                    pinned_session_id,
                    priced_usd: accum.priced_ticks as f64
                        / mj_core::usage::USD_TICKS_PER_DOLLAR as f64,
                    priced_turns: accum.priced_turns,
                    unpriced_turns: accum.unpriced_turns,
                }
            },
        )
        .collect())
}

/// Bounded query for local category burn switchover (`N >= min_samples`).
/// Intended for lazy startup / hourly background refresh, never hot paths.
pub fn load_category_burn_observations(
    min_samples: usize,
    max_per_category: usize,
) -> Result<BTreeMap<String, CategoryBurnObservation>> {
    load_category_burn_observations_from(&database_path(), min_samples, max_per_category)
}

pub fn load_category_burn_observations_from(
    path: &Path,
    min_samples: usize,
    max_per_category: usize,
) -> Result<BTreeMap<String, CategoryBurnObservation>> {
    let connection = open_reader(path)?;
    category_burn_observations(&connection, min_samples, max_per_category)
}

fn category_burn_observations(
    connection: &Connection,
    min_samples: usize,
    max_per_category: usize,
) -> Result<BTreeMap<String, CategoryBurnObservation>> {
    let mut results = BTreeMap::new();
    let limit = i64::try_from(max_per_category).unwrap_or(1000);
    let mut session_stmt = connection.prepare(
        "SELECT s.session_id, sc.created_at, s.updated_at
         FROM sessions s
         JOIN session_contexts sc ON sc.session_id = s.session_id
         WHERE s.state IN ('stopped', 'error', 'lost')
           AND EXISTS (
               SELECT 1 FROM session_turn_selections sts
               WHERE sts.session_id = s.session_id
                 AND (sts.category = ?1 OR (?1 = 'orchestrator' AND sts.category = 'supervisor'))
           )
         ORDER BY sc.created_at DESC
         LIMIT ?2",
    )?;
    let mut turn_stmt = connection.prepare(
        "SELECT u.body, sts.model
         FROM session_turn_usage u
         LEFT JOIN session_turn_selections sts
           ON sts.session_id = u.session_id AND sts.command_id = u.command_id
         WHERE u.session_id = ?1",
    )?;

    for &category in OBSERVED_CATEGORIES {
        let sessions = session_stmt
            .query_map(params![category, limit], |row| {
                Ok((
                    row.get::<_, String>(0)?,
                    row.get::<_, String>(1)?,
                    row.get::<_, String>(2)?,
                ))
            })?
            .collect::<rusqlite::Result<Vec<_>>>()?;
        if sessions.len() < min_samples {
            continue;
        }
        let mut usd_samples = Vec::with_capacity(sessions.len());
        let mut duration_hours = Vec::with_capacity(sessions.len());
        for (session_id, created_at, updated_at) in &sessions {
            if let (Ok(start), Ok(end)) = (
                chrono::DateTime::parse_from_rfc3339(created_at),
                chrono::DateTime::parse_from_rfc3339(updated_at),
            ) {
                let secs = end.timestamp().saturating_sub(start.timestamp()).max(60);
                duration_hours.push(secs as f64 / 3600.0);
            }
            let turns = turn_stmt
                .query_map([session_id], |row| {
                    Ok((row.get::<_, String>(0)?, row.get::<_, Option<String>>(1)?))
                })?
                .collect::<rusqlite::Result<Vec<_>>>()?;
            let mut session_ticks: u64 = 0;
            let mut has_cost = false;
            for (body, model) in turns {
                let Ok(outcome) = serde_json::from_str::<ApiTurnOutcome>(&body) else {
                    continue;
                };
                if let Some(usage) = outcome.usage.as_ref()
                    && let Ok(Some(est)) = turn_cost_ticks(usage, model.as_deref())
                {
                    session_ticks = session_ticks.saturating_add(est);
                    has_cost = true;
                }
            }
            if has_cost {
                usd_samples
                    .push(session_ticks as f64 / mj_core::usage::USD_TICKS_PER_DOLLAR as f64);
            }
        }
        if usd_samples.len() >= min_samples && duration_hours.len() >= min_samples {
            let mean_api_usd = usd_samples.iter().sum::<f64>() / usd_samples.len() as f64;
            duration_hours.sort_by(f64::total_cmp);
            let p90_idx = ((duration_hours.len() as f64 * 0.90).ceil() as usize)
                .saturating_sub(1)
                .min(duration_hours.len() - 1);
            results.insert(
                category.to_owned(),
                CategoryBurnObservation {
                    mean_api_usd,
                    p90_duration_hours: duration_hours[p90_idx],
                    sample_count: usd_samples.len().min(duration_hours.len()),
                },
            );
        }
    }
    Ok(results)
}

#[cfg(test)]
mod tests {
    use super::*;
    use mj_core::state::TurnOutcomeKind;
    use mj_core::usage::{TokenUsage, UsageScope};

    fn completed(command: &str, ordinal: u64, input: u64) -> MaterializedTurnOutcome {
        serde_json::from_value(serde_json::json!({
            "command_id":command, "completed_ordinal":ordinal, "completed_at_ms":100,
            "outcome":{"kind":"completed","stop_reason":"EndTurn"},
            "usage":{"scope":"turn","total_tokens":input+10,"input_tokens":input,"output_tokens":10}
        }))
        .unwrap()
    }

    fn configuration(model: &str, effort: &str) -> mj_core::state::SessionConfiguration {
        serde_json::from_value(serde_json::json!({"model":model,"effort":effort})).unwrap()
    }

    // Hard-won: #1763: legacy wakes must be reconciled without scanning on new turns.
    #[test]
    fn legacy_selection_reconciliation_and_new_turn_fast_path() -> Result<()> {
        let dir = tempfile::tempdir()?;
        let path = dir.path().join("reconcile.sqlite");
        save_session_to(&path, &super::super::tests::session("root", "project"))?;
        let mut connection = open(&path)?;
        connection.execute("INSERT INTO session_turn_selections(session_id,command_id,started_at_ms) VALUES ('root','new',123)", [])?;
        let invalid_event = serde_json::json!({"type":"turn_started","data":{"turn":{"steered_into":"receiver","command_id":null}}});
        connection.execute(
            "INSERT INTO api_events(session_id,recorded_at_ms,body) VALUES ('root',1,?1)",
            [invalid_event.to_string()],
        )?;
        assert_eq!(
            session_summary(&connection, "root")?
                .coverage
                .unfinished_turns,
            1
        );
        connection.execute("DELETE FROM api_events", [])?;
        for (id, receiver, time) in [("old", None, 10), ("wake", Some("old"), 20)] {
            connection.execute(
                "INSERT INTO session_turn_selections(session_id,command_id) VALUES ('root',?1)",
                [id],
            )?;
            let event = serde_json::json!({"type":"turn_started","data":{"turn":{"command_id":id,"turn_start_position":time,"started_at_ms":time,"steered_into":receiver}}});
            connection.execute(
                "INSERT INTO api_events(session_id,recorded_at_ms,body) VALUES ('root',?1,?2)",
                params![time, event.to_string()],
            )?;
        }
        let first_page = next_legacy_turn_selection_session_with(&connection, "", None, 1)?;
        assert_eq!(
            first_page,
            LegacyTurnSelectionScan::Continue {
                session_after: "root".into(),
                command_after: "new".into(),
            }
        );
        let found = next_legacy_turn_selection_session_with(&connection, "root", Some("new"), 1)?;
        assert!(matches!(
            found,
            LegacyTurnSelectionScan::Found { ref session_id, frontier }
                if session_id == "root" && frontier > 0
        ));
        let cursor =
            reconcile_legacy_turn_selections_with(&mut connection, "root", 0, i64::MAX)?.unwrap();
        assert!(
            reconcile_legacy_turn_selections_with(&mut connection, "root", cursor, i64::MAX)?
                .is_none()
        );
        assert_eq!(
            next_legacy_turn_selection_session_with(&connection, "", None, 10)?,
            LegacyTurnSelectionScan::Done
        );
        let old: Option<i64> = connection.query_row("SELECT started_at_ms FROM session_turn_selections WHERE session_id='root' AND command_id='old'", [], |r| r.get(0))?;
        assert_eq!(old, Some(10));
        let wake: bool = connection.query_row("SELECT EXISTS(SELECT 1 FROM session_turn_selections WHERE session_id='root' AND command_id='wake')", [], |r| r.get(0))?;
        assert!(!wake);
        assert_eq!(
            session_summary(&connection, "root")?
                .coverage
                .unfinished_turns,
            2
        );
        Ok(())
    }

    // Hard-won: #1763: steered wakes left coverage permanently unfinished.
    #[test]
    fn steered_wakes_do_not_create_unfinished_turns() -> Result<()> {
        for ending in ["complete", "cancel", "interrupt"] {
            let dir = tempfile::tempdir()?;
            let path = dir.path().join("steering.sqlite");
            save_session_to(&path, &super::super::tests::session("root", "project"))?;
            let turn = |id: &str, receiver: Option<&str>, ordinal| MaterializedTurn {
                command_id: id.into(),
                accepted_ordinal: None,
                turn_start_position: ordinal,
                started_at_ms: ordinal as i64,
                steered_into: receiver.map(str::to_owned),
            };
            let apply = |ordinal: u64, mutation: MaterializedSessionMutation| -> Result<()> {
                apply_projection_event_test(
                    &path,
                    "root",
                    ordinal,
                    &format!("{:064x}", ordinal - 1),
                    &format!("{:064x}", ordinal),
                    &mutation,
                )?;
                Ok(())
            };
            for (ordinal, id, receiver) in [
                (1, "T0", None),
                (2, "W1", Some("T0")),
                (3, "W2", Some("T0")),
            ] {
                apply(
                    ordinal,
                    MaterializedSessionMutation {
                        active_turn: Some(Some(turn(id, receiver, ordinal))),
                        ..Default::default()
                    },
                )?;
            }
            assert_eq!(
                load_session_usage_from(&path, "root", 0, 100)?
                    .unwrap()
                    .coverage
                    .unfinished_turns,
                1
            );
            let mut outcome = completed("T0", 4, 42);
            if ending == "cancel" {
                outcome.usage = None;
                outcome.outcome = TurnOutcomeKind::Completed {
                    stop_reason: "Cancelled".into(),
                };
            } else if ending == "interrupt" {
                outcome.usage = None;
                outcome.outcome = TurnOutcomeKind::Interrupted {
                    message: "interrupted".into(),
                    reason: None,
                };
            }
            apply(
                4,
                MaterializedSessionMutation {
                    active_turn: Some(None),
                    last_turn_outcome: Some(outcome),
                    ..Default::default()
                },
            )?;
            assert_eq!(
                load_session_usage_from(&path, "root", 0, 100)?
                    .unwrap()
                    .coverage
                    .unfinished_turns,
                0
            );
            apply(
                5,
                MaterializedSessionMutation {
                    active_turn: Some(Some(turn("T1", None, 5))),
                    ..Default::default()
                },
            )?;
            assert_eq!(
                load_session_usage_from(&path, "root", 0, 100)?
                    .unwrap()
                    .coverage
                    .unfinished_turns,
                1
            );
        }
        Ok(())
    }

    // Hard-won: #1763: retained legacy wake selections have no usage row.
    #[test]
    fn historical_steered_selections_are_excluded_from_session_and_tree() -> Result<()> {
        let dir = tempfile::tempdir()?;
        let path = dir.path().join("historical-steering.sqlite");
        save_session_to(&path, &super::super::tests::session("root", "project"))?;
        let connection = open(&path)?;
        for id in ["W1", "W2"] {
            connection.execute(
                "INSERT INTO session_turn_selections(session_id,command_id) VALUES ('root',?1)",
                [id],
            )?;
            let body = serde_json::json!({"type":"turn_started","data":{"turn":{"command_id":id,"turn_start_position":1,"started_at_ms":1,"steered_into":"T0"}}});
            connection.execute(
                "INSERT INTO api_events(session_id,recorded_at_ms,body) VALUES ('root',1,?1)",
                [body.to_string()],
            )?;
        }
        connection.execute(
            "INSERT INTO session_turn_selections(session_id,command_id) VALUES ('root','T0')",
            [],
        )?;
        connection.execute("INSERT INTO session_turn_usage(session_id,command_id,completed_ordinal,body) VALUES ('root','T0',4,?1)", [serialize_turn_outcome(&completed("T0", 4, 42))?])?;
        drop(connection);
        assert_eq!(
            load_session_usage_from(&path, "root", 0, 100)?
                .unwrap()
                .coverage
                .unfinished_turns,
            0
        );
        assert_eq!(
            load_usage_tree_from(&path, "root")?
                .unwrap()
                .summary
                .coverage
                .unfinished_turns,
            0
        );
        Ok(())
    }

    #[test]
    fn semantic_turn_migration_preserves_all_billed_turns_and_exact_last_turns() -> Result<()> {
        let directory = tempfile::tempdir()?;
        let path = directory.path().join("semantic-turns.sqlite3");
        let turns = super::super::turn_outcome::tests::legacy_turns();
        for turn in &turns {
            save_session_to(
                &path,
                &super::super::tests::session(&turn.command_id, "project"),
            )?;
            let mut session = MaterializedSession::empty(&turn.command_id);
            session.last_turn_outcome = Some(turn.clone());
            save_materialized_session_to(&path, &session)?;
        }
        let connection = Connection::open(&path)?;
        for turn in &turns {
            connection.execute(
                "INSERT INTO session_turn_usage VALUES (?1,?1,?2,?3,?4)",
                params![
                    turn.command_id,
                    turn.completed_ordinal,
                    turn.turn_start_position,
                    serialize_turn_outcome(turn)?
                ],
            )?;
        }
        let before = turns
            .iter()
            .map(|turn| session_summary(&connection, &turn.command_id))
            .collect::<Result<Vec<_>>>()?;
        for turn in &turns {
            let body = serde_json::to_string(turn)?;
            connection.execute(
                "UPDATE session_turn_usage SET body=?2 WHERE session_id=?1",
                params![turn.command_id, body],
            )?;
            connection.execute(
                "UPDATE materialized_sessions SET last_turn_outcome_json=?2 WHERE session_id=?1",
                params![turn.command_id, body],
            )?;
        }
        super::super::schema::restore_github_v84_schema(&connection);
        super::super::schema::restore_pre101_subagent_preference(&connection);
        super::super::schema::restore_review_state_schema(&connection, 81);
        super::super::schema::restore_pre153_transcript_layout(&connection);
        super::super::schema::restore_pre185_materialized_sessions(&connection);
        connection.execute_batch("DROP TABLE IF EXISTS operator_away_requests; DROP TABLE IF EXISTS operator_away_workers; DROP TABLE IF EXISTS operator_away; ALTER TABLE subagent_sessions DROP COLUMN notification_epoch; ALTER TABLE session_restart_intents DROP COLUMN automatic; ALTER TABLE session_turn_selections DROP COLUMN profile; DELETE FROM schema_migrations WHERE version>=82; UPDATE schema_compatibility SET minimum_compatible_version=81; PRAGMA user_version=81;")?;
        drop(connection);
        super::super::schema::forget_verified_schema(&path);
        let connection = open(&path)?;
        let state = super::super::schema::read_schema_state(&connection)?;
        assert_eq!(state.revision, super::super::SCHEMA_VERSION);
        assert_eq!(
            state.minimum_compatible,
            Some(super::super::schema::MINIMUM_COMPATIBLE_VERSION)
        );
        assert!(state.ensure_supported_by(81).is_err());
        for (turn, before) in turns.iter().zip(before) {
            assert_eq!(session_summary(&connection, &turn.command_id)?, before);
            let page = load_session_usage_from(&path, &turn.command_id, 0, 100)?.unwrap();
            assert_eq!(page.turns.as_slice(), std::slice::from_ref(turn));
            assert_eq!(page.coverage.recorded_turns, 1);
            assert_eq!(page.totals["input_tokens"].tokens, 42);
            assert_eq!(
                read_materialized_turn_state(&connection, &turn.command_id)?
                    .unwrap()
                    .2,
                Some(turn.clone())
            );
            let body: String = connection.query_row(
                "SELECT last_turn_outcome_json FROM materialized_sessions WHERE session_id=?1",
                [&turn.command_id],
                |row| row.get(0),
            )?;
            assert_eq!(
                serde_json::from_str::<mj_core::event_outcome::ApiTurnOutcome>(&body)?,
                mj_core::event_outcome::ApiTurnOutcome::from(turn)
            );
        }
        Ok(())
    }

    #[test]
    fn turn_selections_follow_event_order_and_survive_cleanup_and_replay() -> Result<()> {
        let dir = tempfile::tempdir()?;
        let path = dir.path().join("usage.sqlite");
        save_session_to(&path, &super::super::tests::session("root", "project"))?;
        save_session_to(&path, &super::super::tests::session("child", "project"))?;
        let connection = open(&path)?;
        connection.execute(
            "INSERT INTO subagent_accounting(child_session_id,parent_session_id,task_name) VALUES ('child','root','investigate')",
            [],
        )?;
        drop(connection);
        let events = [
            MaterializedSessionMutation {
                configuration: Some(configuration("sol", "high")),
                active_turn: Some(Some(MaterializedTurn {
                    command_id: "one".into(),
                    accepted_ordinal: None,
                    turn_start_position: 1,
                    started_at_ms: 1,
                    steered_into: None,
                })),
                ..Default::default()
            },
            MaterializedSessionMutation {
                active_turn: Some(None),
                last_turn_outcome: Some(completed("one", 2, 20)),
                ..Default::default()
            },
            MaterializedSessionMutation {
                configuration: Some(configuration("luna", "low")),
                active_turn: Some(Some(MaterializedTurn {
                    command_id: "two".into(),
                    accepted_ordinal: None,
                    turn_start_position: 3,
                    started_at_ms: 3,
                    steered_into: None,
                })),
                ..Default::default()
            },
            MaterializedSessionMutation {
                active_turn: Some(None),
                last_turn_outcome: Some(completed("two", 4, 40)),
                ..Default::default()
            },
            MaterializedSessionMutation {
                active_turn: Some(Some(MaterializedTurn {
                    command_id: "crashed".into(),
                    accepted_ordinal: None,
                    turn_start_position: 5,
                    started_at_ms: 5,
                    steered_into: None,
                })),
                ..Default::default()
            },
        ];
        for _ in 0..2 {
            apply_projection_page_test(&path, "child", |page| {
                for (i, event) in events.iter().enumerate() {
                    page.apply(
                        i as u64 + 1,
                        &format!("{:064x}", i),
                        &format!("{:064x}", i + 1),
                        event,
                    )?;
                }
                Ok(())
            })?;
        }
        let before = load_session_usage_from(&path, "child", 0, 1)?.unwrap();
        assert_eq!(before.turn_selections["one"].model.as_deref(), Some("sol"));
        assert_eq!(before.by_model.len(), 2);
        assert_eq!(before.coverage.unfinished_turns, 1);
        assert_eq!(before.by_model[0].selection.effort.as_deref(), Some("low"));
        let later = load_session_usage_from(&path, "child", 2, 1)?.unwrap();
        assert_eq!(later.turn_selections["two"].model.as_deref(), Some("luna"));
        assert_eq!(before.totals["input_tokens"].tokens, 60);
        delete_session_from(&path, "child")?;
        delete_session_from(&path, "root")?;
        assert_eq!(
            before,
            load_session_usage_from(&path, "child", 0, 1)?.unwrap()
        );
        let tree = load_usage_tree_from(&path, "root")?.unwrap();
        assert_eq!(tree.sessions.len(), 2);
        assert_eq!(tree.summary.totals, before.totals);
        assert_eq!(tree.summary.by_model, before.by_model);
        assert_eq!(tree.summary.coverage.unfinished_turns, 1);
        assert!(tree.sessions.iter().all(|s| !s.operational_session_present));
        assert_eq!(tree.sessions[0].task_name.as_deref(), Some("investigate"));
        Ok(())
    }

    // Hard-won: #1554: a reviewer's projected configuration can omit the
    // effort its harness was launched with, leaving session_turn_selections
    // without the effort the review-arms eval reads.
    #[test]
    fn reviewer_turn_selections_fall_back_to_the_registered_launch_settings() -> Result<()> {
        let dir = tempfile::tempdir()?;
        let path = dir.path().join("reviewer-selection.sqlite");
        let parent = super::super::tests::session("root", "project");
        save_session_to(&path, &parent)?;
        let child = super::super::tests::session("reviewer", "project");
        let relation: SubagentRecord = serde_json::from_value(serde_json::json!({
            "kind": "reviewer",
            "child_session_id": child.id,
            "parent_session_id": parent.id,
            "task_name": "review",
            "profile_id": "codex",
            "model": "gpt-6-terra",
            "effort": "xhigh",
            "working_directory": "",
            "initial_prompt": "review",
            "request_key": "review-key",
            "created_at": "2026-11-16T00:00:00Z",
            "handback_tool": true
        }))?;
        super::super::tests::register_test_subagent(&path, &child, &relation)?;
        let events = [
            MaterializedSessionMutation {
                active_turn: Some(Some(MaterializedTurn {
                    command_id: "review-turn-1".into(),
                    accepted_ordinal: None,
                    turn_start_position: 1,
                    started_at_ms: 1,
                    steered_into: None,
                })),
                ..Default::default()
            },
            MaterializedSessionMutation {
                configuration: Some(configuration("sol", "low")),
                active_turn: Some(Some(MaterializedTurn {
                    command_id: "review-turn-2".into(),
                    accepted_ordinal: None,
                    turn_start_position: 3,
                    started_at_ms: 3,
                    steered_into: None,
                })),
                ..Default::default()
            },
        ];
        apply_projection_page_test(&path, &child.id, |page| {
            for (i, event) in events.iter().enumerate() {
                page.apply(
                    i as u64 + 1,
                    &format!("{:064x}", i),
                    &format!("{:064x}", i + 1),
                    event,
                )?;
            }
            Ok(())
        })?;
        let connection = open(&path)?;
        let selection = |command: &str| -> Result<(Option<String>, Option<String>)> {
            Ok(connection.query_row(
                "SELECT model, effort FROM session_turn_selections
                 WHERE session_id=?1 AND command_id=?2",
                params![child.id, command],
                |row| Ok((row.get(0)?, row.get(1)?)),
            )?)
        };
        assert_eq!(
            selection("review-turn-1")?,
            (Some("gpt-6-terra".into()), Some("xhigh".into()))
        );
        assert_eq!(
            selection("review-turn-2")?,
            (Some("sol".into()), Some("low".into()))
        );
        drop(connection);
        delete_session_from(&path, &child.id)?;
        let connection = open(&path)?;
        let retained: (Option<String>, Option<String>) = connection.query_row(
            "SELECT model, effort FROM session_turn_selections
             WHERE session_id=?1 AND command_id='review-turn-1'",
            [&child.id],
            |row| Ok((row.get(0)?, row.get(1)?)),
        )?;
        assert_eq!(retained, (Some("gpt-6-terra".into()), Some("xhigh".into())));
        Ok(())
    }

    #[test]
    fn tree_keeps_registered_descendants_when_operational_state_is_removed() -> Result<()> {
        let dir = tempfile::tempdir()?;
        let path = dir.path().join("tree.sqlite");
        let mut state = State::default();
        for id in ["root", "child", "grandchild"] {
            state
                .sessions
                .insert(id.into(), super::super::tests::session(id, "project"));
        }
        save_state_to(&path, &state)?;
        {
            let (child, parent) = ("child", "root");
            let relation: SubagentRecord = serde_json::from_value(serde_json::json!({
                "child_session_id":child,"parent_session_id":parent,"task_name":child,
                "profile_id":"codex","working_directory":"","initial_prompt":"probe",
                "request_key":child,"created_at":"2026-09-30T00:00:00Z"
            }))?;
            super::super::tests::register_test_subagent(&path, &state.sessions[child], &relation)?;
            state.subagents.insert(child.into(), relation.into());
        }
        save_state_to(&path, &state)?;
        // Operational children cannot delegate today; retained accounting
        // still traverses deeper historical/imported relationships.
        open(&path)?.execute(
            "INSERT INTO subagent_accounting(child_session_id,parent_session_id,task_name) VALUES ('grandchild','child','nested')",
            [],
        )?;
        let before = load_usage_tree_from(&path, "root")?.unwrap();
        assert_eq!(before.sessions.len(), 3);
        for id in state.sessions.keys() {
            super::sessions::delete_session_from(&path, id)?;
        }
        let after = load_usage_tree_from(&path, "root")?.unwrap();
        assert_eq!(after.sessions.len(), 3);
        assert!(
            after
                .sessions
                .iter()
                .all(|s| !s.operational_session_present)
        );
        Ok(())
    }

    #[test]
    fn provider_breakdowns_partition_counters_without_double_counting_or_guessing() -> Result<()> {
        use mj_core::usage::ProviderTurnUsage;
        let mut usage = completed("one", 1, 100).usage.unwrap();
        let mut first = usage.clone();
        first.input_tokens = 30;
        first.output_tokens = 4;
        first.total_tokens = 34;
        let mut second = first.clone();
        second.input_tokens = 60;
        second.output_tokens = 6;
        second.total_tokens = 66;
        usage.provider_details = Some(Box::new(ProviderTurnUsage {
            model_usage: BTreeMap::from([("a".into(), first), ("b".into(), second)]),
            ..Default::default()
        }));
        let selected = UsageSelection {
            model: Some("a".into()),
            effort: Some("high".into()),
        };
        let mut groups = BTreeMap::new();
        attribute(&usage, selected.clone(), &mut groups)?;
        assert_eq!(groups[&selected]["input_tokens"].tokens, 30);
        assert_eq!(
            groups[&UsageSelection {
                model: Some("b".into()),
                effort: None
            }]["input_tokens"]
                .tokens,
            60
        );
        assert_eq!(
            groups[&UsageSelection::default()]["input_tokens"].tokens,
            10
        );
        for (counter, total) in counters(&usage) {
            assert_eq!(
                groups
                    .values()
                    .filter_map(|v| v.get(&counter))
                    .map(|v| v.tokens)
                    .sum::<u64>(),
                total
            );
        }
        usage
            .provider_details
            .as_mut()
            .unwrap()
            .model_usage
            .get_mut("b")
            .unwrap()
            .scope = UsageScope::LastRequest;
        groups.clear();
        attribute(&usage, selected, &mut groups)?;
        assert_eq!(groups.len(), 1);
        assert_eq!(
            groups[&UsageSelection::default()]["input_tokens"].tokens,
            100
        );
        Ok(())
    }

    #[test]
    fn usage_survives_reopening_and_replay_with_honest_coverage() -> Result<()> {
        let dir = tempfile::tempdir()?;
        let path = dir.path().join("usage.sqlite");
        let conn = open(&path)?;
        // Use the same projection setup as the materialized database tests.
        drop(conn);
        save_session_to(&path, &super::super::tests::session("usage", "project"))?;

        let mut turns = Vec::new();
        for (i, scope) in [
            Some(UsageScope::Turn),
            Some(UsageScope::Turn),
            Some(UsageScope::LastRequest),
            None,
            Some(UsageScope::Unspecified),
        ]
        .into_iter()
        .enumerate()
        {
            let turn = MaterializedTurnOutcome {
                work_facts: None,
                answered_through: None,
                diagnostic: Some(mj_core::diagnostic::TurnDiagnostic {
                    message: "Usage limit exceeded".into(),
                    code: Some("provider.auth_error".into()),
                    http_status: Some(403),
                    reset_at: None,
                    retry_after_seconds: None,
                    login_fingerprint: None,
                }),
                command_id: format!("p{i}"),
                accepted_ordinal: None,
                turn_start_position: Some(i as u64 + 1),
                completed_ordinal: i as u64 + 1,
                completed_at_ms: 100,
                outcome: TurnOutcomeKind::Completed {
                    stop_reason: "EndTurn".into(),
                },
                usage: scope.map(|scope| TokenUsage {
                    provider_details: Some(Box::new(mj_core::usage::ProviderTurnUsage {
                        cost: (i != 0).then(|| {
                            mj_core::usage::ProviderTurnCost::from_usd_ticks(88_767_200, false)
                        }),
                        model_calls: Some(2),
                        api_duration_ms: Some(1700),
                        elapsed_ms: Some(2377),
                        model_usage: BTreeMap::new(),
                    })),
                    scope,
                    total_tokens: 30,
                    input_tokens: 20,
                    output_tokens: 10,
                    thought_tokens: None,
                    cached_read_tokens: Some(if i == 0 { 16 } else { 0 }),
                    cached_write_tokens: None,
                }),
            };
            turns.push(turn);
        }
        for _ in 0..2 {
            apply_projection_page_test(&path, "usage", |page| {
                for turn in &turns {
                    let prior = if turn.completed_ordinal == 1 {
                        mj_core::relay::RELAY_EVENT_GENESIS_DIGEST.into()
                    } else {
                        format!("{:064x}", turn.completed_ordinal - 1)
                    };
                    page.apply(
                        turn.completed_ordinal,
                        &prior,
                        &format!("{:064x}", turn.completed_ordinal),
                        &MaterializedSessionMutation {
                            last_turn_outcome: Some(turn.clone()),
                            provider_cost: Some(ProviderCost {
                                amount: 1.25,
                                currency: "USD".into(),
                                observed_at_ms: 100,
                            }),
                            ..Default::default()
                        },
                    )?;
                }
                Ok(())
            })?;
        }
        open(&path)?.execute(
            "INSERT INTO session_turn_selections(session_id, command_id, model, effort, profile)
             VALUES ('usage', 'p0', 'deepseek-flash', NULL, 'deepseek')",
            [],
        )?;
        let first = load_session_usage_from(&path, "usage", 0, 2)?.unwrap();
        assert_eq!(first.turns.len(), 2);
        let details = first.turns[0]
            .usage
            .as_ref()
            .unwrap()
            .provider_details
            .as_ref()
            .unwrap();
        assert!(details.cost.is_none());
        assert_eq!(details.elapsed_ms, Some(2377));
        assert_eq!(
            first.turns[0].diagnostic.as_ref().unwrap().http_status,
            Some(403)
        );
        assert_eq!(first.provider_session_cost.as_ref().unwrap().amount, 1.25);
        assert_eq!(first.coverage.recorded_turns, 5);
        assert_eq!(first.coverage.full_turn_reports, 2);
        assert_eq!(first.coverage.last_request_reports, 1);
        assert_eq!(first.coverage.unspecified_reports, 1);
        assert_eq!(first.coverage.missing_reports, 1);
        assert_eq!(first.coverage.provider_cost_turns, 1);
        assert_eq!(first.coverage.estimated_cost_turns, 1);
        assert_eq!(first.coverage.missing_cost_turns, 0);
        // Hard-won: #1449: a cached DeepSeek turn had tokens but no cost.
        assert_eq!(first.turn_cost_usd_ticks, 88_767_200 + 132_960);
        // Only the two whole-turn reports are summed: the last-request and
        // unspecified turns stay out of the totals.
        assert_eq!(first.totals["total_tokens"].tokens, 60);
        assert_eq!(first.totals["total_tokens"].reported_turns, 2);
        assert_eq!(first.totals["cached_read_tokens"].tokens, 16);
        assert!(!first.totals.contains_key("thought_tokens"));
        let next = load_session_usage_from(&path, "usage", first.next_after_seq, 2)?.unwrap();
        assert_eq!(next.turns.len(), 2);
        assert_eq!(next.latest_seq, 5);
        assert_eq!(next.totals, first.totals);
        let last = load_session_usage_from(&path, "usage", next.next_after_seq, 2)?.unwrap();
        assert_eq!(last.turns.len(), 1);
        assert_eq!(
            last.turns[0].usage.as_ref().unwrap().scope,
            UsageScope::Unspecified
        );
        assert_eq!(last.next_after_seq, last.latest_seq);
        assert_eq!(last.totals, first.totals);
        Ok(())
    }

    #[test]
    fn recent_placements_rebuild_identically_from_sqlite() -> Result<()> {
        let dir = tempfile::tempdir()?;
        let path = dir.path().join("placements.sqlite3");
        let conn = open(&path)?;
        let ws: String =
            conn.query_row("SELECT workspace_id FROM workspaces LIMIT 1", [], |r| {
                r.get(0)
            })?;
        let base_ts = 1_795_000_000i64;
        let insert_session = |id: &str, profile: &str, ts: i64| -> Result<()> {
            let rfc = chrono::DateTime::from_timestamp(ts, 0)
                .unwrap()
                .to_rfc3339_opts(chrono::SecondsFormat::Secs, true);
            conn.execute(
                "INSERT INTO session_contexts(session_id, bundle_id, workspace_id, created_at, profile_id) VALUES (?1, 'b1', ?2, ?3, ?4)",
                params![id, ws, rfc, profile],
            )?;
            conn.execute(
                "INSERT INTO sessions(session_id, title, harness_kind, last_profile, target_template_id, state, updated_at)
                 VALUES (?1, 't', 'codex', ?2, 'local', 'running', ?3)",
                params![id, profile, rfc],
            )?;
            Ok(())
        };
        insert_session("old-primary", "codex1", base_ts - 100)?;
        insert_session("new-primary", "codex1", base_ts + 10)?;
        insert_session("new-child", "codex1", base_ts + 20)?;
        conn.execute(
            "INSERT INTO subagent_accounting(child_session_id, parent_session_id, task_name, category)
             VALUES ('new-child', 'new-primary', 'worker', 'subtle')",
            [],
        )?;
        conn.execute(
            "INSERT INTO session_turn_selections(session_id, command_id, model, effort)
             VALUES ('new-child', 'first', 'gpt-6.2-sol', 'high'),
                    ('new-child', 'second', 'gpt-6.2-astra', NULL)",
            [],
        )?;
        drop(conn);

        let rebuilt = load_recent_placements_since_from(&path, base_ts)?;
        assert_eq!(
            rebuilt,
            vec![
                RecentPlacementRow {
                    session_id: "new-primary".into(),
                    profile_id: "codex1".into(),
                    category: "primary".into(),
                    model: None,
                    effort: None,
                    created_at_epoch_seconds: base_ts + 10,
                },
                RecentPlacementRow {
                    session_id: "new-child".into(),
                    profile_id: "codex1".into(),
                    category: "subtle".into(),
                    model: Some("gpt-6.2-astra".into()),
                    effort: None,
                    created_at_epoch_seconds: base_ts + 20,
                },
            ]
        );
        let conn = open(&path)?;
        conn.execute("DELETE FROM sessions WHERE session_id='new-child'", [])?;
        drop(conn);
        assert_eq!(
            load_recent_placements_since_from(&path, base_ts)?,
            vec![
                RecentPlacementRow {
                    session_id: "new-primary".into(),
                    profile_id: "codex1".into(),
                    category: "primary".into(),
                    model: None,
                    effort: None,
                    created_at_epoch_seconds: base_ts + 10,
                },
                RecentPlacementRow {
                    session_id: "new-child".into(),
                    profile_id: "codex1".into(),
                    category: "subtle".into(),
                    model: Some("gpt-6.2-astra".into()),
                    effort: None,
                    created_at_epoch_seconds: base_ts + 20,
                }
            ]
        );
        Ok(())
    }

    #[test]
    fn cell_cost_observations_prefers_provider_cost_caps_per_cell_and_handles_efforts() -> Result<()>
    {
        let dir = tempfile::tempdir()?;
        let path = dir.path().join("cells.sqlite3");
        let conn = open(&path)?;
        let ws: String =
            conn.query_row("SELECT workspace_id FROM workspaces LIMIT 1", [], |r| {
                r.get(0)
            })?;
        let sol = "gpt-6.2-sol";
        let opus = "claude-opus-5-5";
        let haiku = "claude-haiku-5-5";
        let cases = [
            (
                "claude-breakdown",
                "stopped",
                "subtle",
                None,
                None,
                0,
                false,
            ),
            ("minority", "lost", "reviewer", None, None, 0, false),
            ("destroyed", "stopped", "reviewer", None, None, 4, false),
            ("older", "stopped", "subtle", Some("high"), None, 9, false),
            ("partial", "error", "subtle", Some("high"), None, 9, true),
            (
                "latest",
                "stopped",
                " Subtle ",
                None,
                Some(("openai/gpt-6.2-sol", " High ")),
                2,
                false,
            ),
            (
                "mixed-effort",
                "stopped",
                "subtle",
                Some("high"),
                Some((sol, "xhigh")),
                9,
                false,
            ),
            (
                "mixed-model",
                "stopped",
                "subtle",
                Some("high"),
                Some(("gpt-6.2-astra", "high")),
                9,
                false,
            ),
            (
                "last-request",
                "stopped",
                "subtle",
                Some("high"),
                None,
                9,
                false,
            ),
            (
                "missing-usage",
                "stopped",
                "subtle",
                Some("high"),
                None,
                9,
                false,
            ),
            (
                "invalid-outcome",
                "stopped",
                "subtle",
                Some("high"),
                None,
                9,
                false,
            ),
            ("running", "running", "subtle", Some("high"), None, 9, false),
        ];
        for (i, (id, state, category, effort, followup, dollars, partial)) in
            cases.into_iter().enumerate()
        {
            let ts = format!("2026-11-23T00:00:{i:02}Z");
            conn.execute(
                "INSERT INTO session_contexts(session_id, bundle_id, workspace_id, created_at, profile_id)
                 VALUES (?1, 'b1', ?2, ?3, 'codex')", params![id, ws, ts],
            )?;
            conn.execute(
                "INSERT INTO sessions(session_id, title, harness_kind, last_profile, target_template_id, state, updated_at)
                 VALUES (?1, 't', 'codex', 'codex', 'local', ?2, ?3)", params![id, state, ts],
            )?;
            let model = if id == "claude-breakdown" { opus } else { sol };
            conn.execute(
                "INSERT INTO session_turn_selections(session_id, command_id, model, effort, category)
                 VALUES (?1, 'turn', ?2, ?3, ?4)", params![id, model, effort, category],
            )?;
            if let Some((model, effort)) = followup {
                conn.execute(
                    "INSERT INTO session_turn_selections(session_id, command_id, model, effort)
                     VALUES (?1, 'last', ?2, ?3)",
                    params![id, model, effort],
                )?;
            }
            let mut usage = serde_json::json!({
                "scope": "turn", "total_tokens": 500_000, "input_tokens": 500_000,
                "output_tokens": 0
            });
            if id == "claude-breakdown" {
                let model_usage = serde_json::json!({
                    "scope": "turn", "total_tokens": 250_000, "input_tokens": 250_000,
                    "output_tokens": 0
                });
                usage["provider_details"] = serde_json::json!({
                    "model_usage": { (opus): model_usage, (haiku): model_usage }
                });
            } else {
                let cost = mj_core::usage::ProviderTurnCost::from_usd_ticks(
                    dollars * mj_core::usage::USD_TICKS_PER_DOLLAR,
                    partial,
                );
                usage["provider_details"] = serde_json::json!({"cost": cost});
            }
            let body = serde_json::json!({
                "command_id": "turn",
                "completed_ordinal": 1,
                "completed_at_ms": 600_000,
                "outcome": {"kind": "completed", "stop_reason": "EndTurn"},
                "usage": usage
            });
            conn.execute(
                "INSERT INTO session_turn_usage(session_id, command_id, completed_ordinal, turn_start_position, body)
                 VALUES (?1, 'turn', 1, 0, ?2)", params![id, body.to_string()],
            )?;

            let second_body = match id {
                "partial" | "last-request" | "missing-usage" => {
                    let mut body = body;
                    body["command_id"] = serde_json::json!("last");
                    body["completed_ordinal"] = serde_json::json!(2);
                    if id == "last-request" {
                        body["usage"]["scope"] = serde_json::json!("last_request");
                    } else {
                        body["usage"] = serde_json::Value::Null;
                        if id == "partial" {
                            body["outcome"] = serde_json::json!({
                                "kind": "failed", "reason": "quota_limit"
                            });
                        }
                    }
                    Some(body.to_string())
                }
                "invalid-outcome" => Some("{}".into()),
                _ => None,
            };
            if let Some(body) = second_body {
                conn.execute(
                    "INSERT INTO session_turn_usage(session_id, command_id, completed_ordinal, turn_start_position, body)
                     VALUES (?1, 'last', 2, 0, ?2)", params![id, body],
                )?;
            }
        }
        drop(conn);
        super::super::sessions::delete_session_from(&path, "destroyed")?;

        assert_eq!(
            load_cell_cost_observations_from(&path, 2)?,
            BTreeMap::from([
                (
                    CellCostKey {
                        category: "subtle".into(),
                        model: opus.into(),
                        effort: None,
                    },
                    CellCostObservation {
                        // 250k input tokens each at $4.00/M and $0.10/M.
                        total_api_usd: 1.025,
                        sample_count: 1,
                    },
                ),
                (
                    CellCostKey {
                        category: "subtle".into(),
                        model: sol.into(),
                        effort: Some("high".into())
                    },
                    CellCostObservation {
                        total_api_usd: 3.0,
                        sample_count: 2
                    }
                ),
                (
                    CellCostKey {
                        category: "reviewer".into(),
                        model: sol.into(),
                        effort: None
                    },
                    CellCostObservation {
                        total_api_usd: 4.0,
                        sample_count: 2
                    }
                ),
            ])
        );
        let placements = load_recent_placements_since_from(&path, 0)?;
        let latest = placements
            .iter()
            .find(|p| p.session_id == "latest")
            .unwrap();
        assert_eq!(latest.model.as_deref(), Some("openai/gpt-6.2-sol"));
        assert_eq!(latest.effort.as_deref(), Some(" High "));
        Ok(())
    }

    // Hard-won: master 1ab4934ad: category_burn_observations divided 1e10 USD ticks by 1e9, inflating local mean_api_usd 10x.
    #[test]
    fn category_burn_observations_scales_usd_ticks_by_ten_billion() -> Result<()> {
        let dir = tempfile::tempdir()?;
        let path = dir.path().join("store.sqlite3");
        let conn = open(&path)?;
        let ws: String =
            conn.query_row("SELECT workspace_id FROM workspaces LIMIT 1", [], |r| {
                r.get(0)
            })?;
        conn.execute(
            "INSERT INTO session_contexts(session_id, bundle_id, workspace_id, created_at, profile_id)
             VALUES ('s1', 'b1', ?1, '2026-11-23T00:00:00Z', 'codex3')",
            params![ws],
        )?;
        conn.execute(
            "INSERT INTO sessions(session_id, title, harness_kind, last_profile, target_template_id, state, updated_at)
             VALUES ('s1', 't', 'codex', 'codex3', 'local', 'stopped', '2026-11-23T00:10:00Z')",
            [],
        )?;
        conn.execute(
            "INSERT INTO session_turn_selections(session_id, command_id, model, effort, profile, category)
             VALUES ('s1', 'cmd-1', 'gpt-6.2-sol', 'medium', 'codex3', 'subtle')",
            [],
        )?;
        // gpt-6.2-sol input rate is $2 / 1M tokens -> 500,000 input tokens = $1.00 (10^10 ticks).
        let body = serde_json::json!({
            "command_id": "cmd-1",
            "completed_ordinal": 1,
            "completed_at_ms": 600_000,
            "outcome": {"kind": "completed", "stop_reason": "EndTurn"},
            "usage": {"scope": "turn", "total_tokens": 500_000, "input_tokens": 500_000, "output_tokens": 0}
        })
        .to_string();
        conn.execute(
            "INSERT INTO session_turn_usage(session_id, command_id, completed_ordinal, turn_start_position, body)
             VALUES ('s1', 'cmd-1', 1, 0, ?1)",
            params![body],
        )?;
        drop(conn);

        let observed = load_category_burn_observations_from(&path, 1, 100)?;
        let subtle = observed.get("subtle").expect("subtle observation");
        assert!(
            (subtle.mean_api_usd - 1.0).abs() < 1e-6,
            "expected $1.00 for 10^10 USD ticks, got {}",
            subtle.mean_api_usd
        );
        Ok(())
    }

    fn insert_demand_turn(
        connection: &Connection,
        session: &str,
        command: &str,
        ordinal: u64,
        completed_at_ms: i64,
        usage: serde_json::Value,
    ) -> Result<()> {
        let turn: MaterializedTurnOutcome = serde_json::from_value(serde_json::json!({
            "command_id": command, "completed_ordinal": ordinal,
            "completed_at_ms": completed_at_ms,
            "outcome": {"kind":"completed","stop_reason":"EndTurn"},
            "usage": usage
        }))?;
        connection.execute(
            "INSERT INTO session_turn_usage(session_id, command_id, completed_ordinal, turn_start_position, body)
             VALUES (?1, ?2, ?3, 0, ?4)",
            params![session, command, ordinal, serialize_turn_outcome(&turn)?],
        )?;
        Ok(())
    }

    // 500,000 input tokens on gpt-6.2-sol at $2 / 1M tokens prices to $1.00.
    fn priced_demand_usage() -> serde_json::Value {
        serde_json::json!({"scope":"turn","total_tokens":500_000,"input_tokens":500_000,"output_tokens":0})
    }

    fn insert_demand_selection(
        connection: &Connection,
        session: &str,
        command: &str,
        model: Option<&str>,
        profile: Option<&str>,
    ) -> Result<()> {
        connection.execute(
            "INSERT INTO session_turn_selections(session_id, command_id, model, profile)
             VALUES (?1, ?2, ?3, ?4)",
            params![session, command, model, profile],
        )?;
        Ok(())
    }

    fn bucket(
        hour_start_ms: i64,
        profile: Option<&str>,
        role: &str,
        model: Option<&str>,
        pinned: Option<&str>,
        totals: (f64, u64, u64),
    ) -> HourlyRoleDemandBucket {
        HourlyRoleDemandBucket {
            hour_start_ms,
            profile_id: profile.map(str::to_owned),
            role: role.into(),
            model: model.map(str::to_owned),
            pinned_session_id: pinned.map(str::to_owned),
            priced_usd: totals.0,
            priced_turns: totals.1,
            unpriced_turns: totals.2,
        }
    }

    #[test]
    fn hourly_role_demand_query_uses_the_completed_time_index() -> Result<()> {
        let dir = tempfile::tempdir()?;
        let path = dir.path().join("demand-index.sqlite3");
        let connection = open(&path)?;
        let mut statement =
            connection.prepare(&format!("EXPLAIN QUERY PLAN {HOURLY_ROLE_DEMAND_SQL}"))?;
        let plan = statement
            .query_map(params![0i64, 1i64], |row| row.get::<_, String>(3))?
            .collect::<rusqlite::Result<Vec<_>>>()?;
        assert!(
            plan.iter().any(|detail| {
                detail.contains("SEARCH u USING INDEX session_turn_usage_completed_time")
            }),
            "hourly demand query does not range-scan the completed-time index: {plan:?}"
        );
        assert!(
            !plan.iter().any(|detail| detail.contains("SCAN u")),
            "hourly demand query falls back to a full table scan: {plan:?}"
        );
        Ok(())
    }

    #[test]
    fn hourly_role_demand_buckets_classify_pin_price_and_aggregate() -> Result<()> {
        let dir = tempfile::tempdir()?;
        let path = dir.path().join("demand.sqlite3");
        let hour = 1_800_000_000_000; // an exact clock-hour boundary
        let catalogs = mj_core::usage::model_catalog::ModelCatalogs::default();
        for id in [
            "root", "orch", "rev", "brief", "oracle", "subtle", "sf", "worker",
        ] {
            save_session_to(&path, &super::super::tests::session(id, "project"))?;
        }
        let connection = open(&path)?;
        connection.execute_batch(
            "INSERT INTO subagent_accounting(child_session_id, parent_session_id, task_name, category, kind)
             VALUES ('orch','root','manage','supervisor',NULL),
                    ('rev','root','review',NULL,'reviewer'),
                    ('brief','root','brief','brief_writer',NULL),
                    ('oracle','root','consult',NULL,'oracle'),
                    ('subtle','root','think','subtle','worker'),
                    ('sf','root','work','straightforward','worker'),
                    ('worker','root','work',NULL,'worker');",
        )?;
        for (index, session) in ["orch", "rev", "brief", "oracle", "subtle", "sf", "worker"]
            .into_iter()
            .enumerate()
        {
            let command = format!("c-{session}");
            insert_demand_selection(
                &connection,
                session,
                &command,
                Some("gpt-6.2-sol"),
                Some("codex"),
            )?;
            insert_demand_turn(
                &connection,
                session,
                &command,
                index as u64 + 1,
                hour + 100,
                priced_demand_usage(),
            )?;
        }
        // The root aggregates a priced and an unpriced turn into separate model
        // buckets in one hour, plus a second priced turn in the next hour.
        insert_demand_selection(
            &connection,
            "root",
            "r1",
            Some("gpt-6.2-sol"),
            Some("codex"),
        )?;
        insert_demand_turn(
            &connection,
            "root",
            "r1",
            8,
            hour + 100,
            priced_demand_usage(),
        )?;
        insert_demand_selection(
            &connection,
            "root",
            "r2",
            Some("custom-model"),
            Some("codex"),
        )?;
        insert_demand_turn(
            &connection,
            "root",
            "r2",
            9,
            hour + 200,
            priced_demand_usage(),
        )?;
        insert_demand_selection(
            &connection,
            "root",
            "r3",
            Some("gpt-6.2-sol"),
            Some("codex"),
        )?;
        insert_demand_turn(
            &connection,
            "root",
            "r3",
            10,
            hour + mj_core::usage::HOUR_MS + 100,
            priced_demand_usage(),
        )?;
        drop(connection);

        let buckets = load_hourly_role_demand_buckets_from(
            &path,
            hour,
            hour + 2 * mj_core::usage::HOUR_MS - 1,
            &catalogs,
        )?;
        let expected = vec![
            bucket(
                hour,
                Some("codex"),
                "brief_writer",
                Some("gpt-6.2-sol"),
                None,
                (1.0, 1, 0),
            ),
            bucket(
                hour,
                Some("codex"),
                "oracle",
                Some("gpt-6.2-sol"),
                None,
                (1.0, 1, 0),
            ),
            bucket(
                hour,
                Some("codex"),
                "orchestrator",
                Some("gpt-6.2-sol"),
                Some("orch"),
                (1.0, 1, 0),
            ),
            bucket(
                hour,
                Some("codex"),
                "primary",
                Some("custom-model"),
                Some("root"),
                (0.0, 0, 1),
            ),
            bucket(
                hour,
                Some("codex"),
                "primary",
                Some("gpt-6.2-sol"),
                Some("root"),
                (1.0, 1, 0),
            ),
            bucket(
                hour,
                Some("codex"),
                "reviewer",
                Some("gpt-6.2-sol"),
                None,
                (1.0, 1, 0),
            ),
            bucket(
                hour,
                Some("codex"),
                "straightforward",
                Some("gpt-6.2-sol"),
                None,
                (1.0, 1, 0),
            ),
            bucket(
                hour,
                Some("codex"),
                "subagent",
                Some("gpt-6.2-sol"),
                None,
                (1.0, 1, 0),
            ),
            bucket(
                hour,
                Some("codex"),
                "subtle",
                Some("gpt-6.2-sol"),
                None,
                (1.0, 1, 0),
            ),
            bucket(
                hour + mj_core::usage::HOUR_MS,
                Some("codex"),
                "primary",
                Some("gpt-6.2-sol"),
                Some("root"),
                (1.0, 1, 0),
            ),
        ];
        assert_eq!(buckets, expected);
        Ok(())
    }

    #[test]
    fn hourly_role_demand_buckets_recover_profiles_and_leave_ghosts_unattributed() -> Result<()> {
        let dir = tempfile::tempdir()?;
        let path = dir.path().join("demand-profiles.sqlite3");
        let hour = 1_800_000_000_000;
        let catalogs = mj_core::usage::model_catalog::ModelCatalogs::default();
        let mut orphan = super::super::tests::session("orphan", "project");
        orphan.last_profile = "codex2".into();
        let mut withsel = super::super::tests::session("withsel", "project");
        withsel.last_profile = "codex2".into();
        save_session_to(&path, &orphan)?;
        save_session_to(&path, &withsel)?;
        let connection = open(&path)?;
        let ws: String =
            connection.query_row("SELECT workspace_id FROM workspaces LIMIT 1", [], |r| {
                r.get(0)
            })?;
        // A turn body remains after a destroyed session's operational row: the
        // context satisfies the foreign key, but no `sessions` row is left to
        // recover a profile from.
        connection.execute(
            "INSERT INTO session_contexts(session_id, bundle_id, workspace_id, created_at, profile_id)
             VALUES ('ghost', 'b1', ?1, '2026-11-23T00:00:00Z', 'codex')",
            params![ws],
        )?;
        // No selection row at all: the session's last profile must carry the turn.
        insert_demand_turn(
            &connection,
            "orphan",
            "o1",
            1,
            hour + 100,
            priced_demand_usage(),
        )?;
        // The selection's own profile wins over the session's current one.
        insert_demand_selection(&connection, "withsel", "w1", None, Some("codex3"))?;
        insert_demand_turn(
            &connection,
            "withsel",
            "w1",
            1,
            hour + 100,
            priced_demand_usage(),
        )?;
        insert_demand_turn(
            &connection,
            "ghost",
            "g1",
            1,
            hour + 100,
            priced_demand_usage(),
        )?;
        drop(connection);

        let buckets = load_hourly_role_demand_buckets_from(
            &path,
            hour,
            hour + mj_core::usage::HOUR_MS - 1,
            &catalogs,
        )?;
        assert_eq!(
            buckets,
            vec![
                bucket(hour, None, "primary", None, Some("ghost"), (0.0, 0, 1)),
                bucket(
                    hour,
                    Some("codex2"),
                    "primary",
                    None,
                    Some("orphan"),
                    (0.0, 0, 1)
                ),
                bucket(
                    hour,
                    Some("codex3"),
                    "primary",
                    None,
                    Some("withsel"),
                    (0.0, 0, 1)
                ),
            ]
        );
        Ok(())
    }
}
