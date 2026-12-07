//! State-transition tests for the shared activity mechanism.
//!
//! Every test drives the functions directly with made-up facts: no relay, no
//! worker, no daemon. That is the point of the module — the decisions these
//! tests cover used to live in six places, none of which could be tested
//! without a live session.

use super::*;
use agent_client_protocol::v1::schema::ToolCallStatus;

const MINUTE: u64 = 60_000;
const NOW: i64 = 1_000_000_000;

fn tool(id: &str, started_at_ms: i64) -> InFlightToolCall {
    InFlightToolCall {
        title: None,
        tool_call_id: id.to_owned(),
        status: ToolCallStatus::InProgress,
        started_at_ms,
    }
}

fn policy(silence_minutes: u64, tool_call_minutes: u64) -> StallPolicy {
    StallPolicy {
        silence: (silence_minutes > 0).then(|| Duration::from_millis(silence_minutes * MINUTE)),
        tool_call: (tool_call_minutes > 0)
            .then(|| Duration::from_millis(tool_call_minutes * MINUTE)),
    }
}

/// The failure in issue #1020: a harness blocked in a long tool call sends no
/// protocol traffic for the whole of a twenty-minute build, and used to have
/// its turn failed for it.
// Hard-won: 88fbe7a: long-running build/open tool calls were incorrectly reported as a stall.
#[test]
fn a_running_tool_call_is_not_a_stall() {
    let facts = ActivityFacts {
        execution: RelayExecutionState::Running,
        prompt_started_at_ms: Some(NOW - 40 * MINUTE as i64),
        last_acp_activity_at_ms: Some(NOW - 30 * MINUTE as i64),
        tools_in_flight: vec![tool("cargo-nextest", NOW - 30 * MINUTE as i64)],
        ..ActivityFacts::default()
    };
    assert_eq!(
        stall_verdict(&facts, policy(10, 240), NOW),
        StallVerdict::Live
    );
}

#[test]
fn a_tool_call_that_outlives_its_bound_is_a_stall_naming_the_call() {
    let facts = ActivityFacts {
        execution: RelayExecutionState::Running,
        last_acp_activity_at_ms: Some(NOW - 250 * MINUTE as i64),
        tools_in_flight: vec![tool("job-output", NOW - 250 * MINUTE as i64)],
        ..ActivityFacts::default()
    };
    assert_eq!(
        stall_verdict(&facts, policy(10, 240), NOW),
        StallVerdict::ToolCall {
            tool_call_id: "job-output".into(),
            running_ms: 250 * MINUTE,
            silent_ms: 250 * MINUTE,
        }
    );
}

/// A turn with no recorded activity at all has not started; absence of
/// evidence must not be read as silence.
#[test]
fn an_empty_activity_clock_is_not_a_stall() {
    let facts = ActivityFacts::default();
    assert_eq!(
        stall_verdict(&facts, policy(10, 240), NOW),
        StallVerdict::Live
    );
}

/// What is in flight changes while the watchdog waits, so it never sleeps
/// through to a bound it worked out from facts that have since moved on. This
/// was a real bug: with a long bound the watchdog slept past a tool call
/// opening and ending, and the tool-call bound never tripped at all.
// Hard-won: a11622f: watchdog sleep across an open/close transition delayed enforcement of the tool bound.
#[test]
fn the_watchdog_never_sleeps_past_a_change_in_what_is_in_flight() {
    let with_tool = ActivityFacts {
        last_acp_activity_at_ms: Some(NOW - 9 * MINUTE as i64),
        tools_in_flight: vec![tool("build", NOW - 100 * MINUTE as i64)],
        ..ActivityFacts::default()
    };
    let silent = ActivityFacts {
        last_acp_activity_at_ms: Some(NOW - 9 * MINUTE as i64),
        ..ActivityFacts::default()
    };
    for facts in [&with_tool, &silent, &ActivityFacts::default()] {
        let wait = policy(10, 240).next_check(facts, NOW);
        assert!(
            wait >= StallPolicy::CHECK_FLOOR && wait <= StallPolicy::CHECK_CEILING,
            "{facts:?} waited {wait:?}"
        );
    }

    // A bound that is closer than the ceiling is waited on exactly.
    let nearly_silent = ActivityFacts {
        last_acp_activity_at_ms: Some(NOW - 9_800),
        ..ActivityFacts::default()
    };
    assert_eq!(
        StallPolicy {
            silence: Some(Duration::from_secs(10)),
            tool_call: None,
        }
        .next_check(&nearly_silent, NOW),
        Duration::from_millis(200)
    );
}

/// The failure in issue #1025: while the daemon cannot see the worker it used
/// to report the default value of an enum, which is `Idle`, about a session
/// whose turn was still running.
// Hard-won: 88fbe7a: missing live activity after daemon disconnect was incorrectly treated as idle.
#[test]
fn a_disconnected_daemon_never_reports_idle() {
    let state = while_disconnected(
        MaterializedExecutionState::Running {
            started_at_ms: NOW - 70 * MINUTE as i64,
        },
        Some(NOW),
    );
    assert!(!state.is_idle(), "{state:?}");
    assert!(state.has_work_in_flight(), "{state:?}");
    assert!(state.is_working(), "{state:?}");
    assert_eq!(state.chat_phase(), RelayExecutionState::Running);
    assert_eq!(
        state.last_known(),
        &ActivityState::Turn {
            started_at_ms: Some(NOW - 70 * MINUTE as i64),
            last_activity_at_ms: None,
        }
    );

    let was_idle = while_disconnected(MaterializedExecutionState::Idle, Some(NOW));
    assert!(!was_idle.is_idle(), "unknown is never confirmed idle");
    assert_eq!(was_idle.chat_phase(), RelayExecutionState::Idle);
    // Even when the last thing known was idleness, the session may have
    // started a turn since. Killing its worker or cutting a checkpoint
    // against it could destroy work, so it still counts as holding some.
    assert!(
        was_idle.has_work_in_flight(),
        "a session nobody can see is never safe to replace"
    );
    assert!(
        !was_idle.is_working(),
        "but it is not known to be computing"
    );
}

/// A worker that is truly gone must still be recoverable: reporting `Unknown`
/// about it would make the restart and checkpoint paths wait forever for work
/// that no longer exists.
#[test]
fn a_lost_worker_is_still_recovered() {
    let closed = while_disconnected(MaterializedExecutionState::Closed, Some(NOW));
    assert_eq!(closed, ActivityState::Closed);
    assert!(
        !closed.has_work_in_flight(),
        "a closed session holds nothing"
    );
    assert!(!closed.is_working());

    // The same through the facts the controller syncs from a worker that has
    // stopped: nothing blocks the restart path.
    let facts = ActivityFacts {
        execution: RelayExecutionState::Closed,
        // Stale live evidence from before it stopped must not resurrect it.
        tools_in_flight: vec![tool("orphan", NOW - MINUTE as i64)],
        queued_commands: 2,
        active_agent_terminals: 1,
        ..ActivityFacts::default()
    };
    assert_eq!(classify(&facts), ActivityState::Closed);
    assert!(!has_work_in_flight(&facts));
    assert_eq!(checkpoint_blocker(&facts, HarnessKind::Kimi), None);
}

/// B-5: a Codex adapter that restarted (or a restarted worker) is not
/// replaceable until the adapter reports goal and execution state again. The
/// blockers say so, and agree with `safe_to_replace` in every case.
#[test]
fn a_restarted_codex_adapter_blocks_replacement_until_it_reports_again() {
    let restarted = ActivityFacts {
        goal_synchronized: false,
        ..ActivityFacts::default()
    };
    assert!(!safe_to_replace(&restarted, HarnessKind::Codex));
    let blockers = replacement_blockers(
        &restarted,
        HarnessKind::Codex,
        WorkerReplacement::AutomaticUpgrade,
    );
    assert_eq!(blockers.len(), 1);
    assert!(blockers[0].contains("has not reported goal and execution state"));
    // The same facts do not block a harness that has no goal state.
    assert!(safe_to_replace(&restarted, HarnessKind::Claude));

    let reported = ActivityFacts {
        goal_synchronized: true,
        ..restarted
    };
    assert!(safe_to_replace(&reported, HarnessKind::Codex));
    assert!(
        replacement_blockers(
            &reported,
            HarnessKind::Codex,
            WorkerReplacement::AutomaticUpgrade
        )
        .is_empty()
    );
}

#[test]
fn replacement_blockers_agree_with_safe_to_replace() {
    let busy_facts = [
        ActivityFacts::default(),
        ActivityFacts {
            goal_synchronized: true,
            background_work_known: Some(true),
            ..ActivityFacts::default()
        },
        ActivityFacts {
            prompt_started_at_ms: Some(NOW),
            goal_synchronized: true,
            ..ActivityFacts::default()
        },
        ActivityFacts {
            queued_commands: 2,
            ..ActivityFacts::default()
        },
        ActivityFacts {
            checkpoint_barrier: true,
            goal_synchronized: true,
            ..ActivityFacts::default()
        },
        ActivityFacts {
            background_commands: 1,
            goal_synchronized: true,
            ..ActivityFacts::default()
        },
        ActivityFacts {
            execution: RelayExecutionState::Running,
            goal_synchronized: true,
            ..ActivityFacts::default()
        },
        // A closed session is quiet even with a stale barrier flag; the
        // reasons must agree.
        ActivityFacts {
            execution: RelayExecutionState::Closed,
            checkpoint_barrier: true,
            goal_synchronized: true,
            ..ActivityFacts::default()
        },
    ];
    for facts in &busy_facts {
        for harness in [
            HarnessKind::Codex,
            HarnessKind::Kimi,
            HarnessKind::Claude,
            HarnessKind::Antigravity,
        ] {
            assert_eq!(
                replacement_blockers(facts, harness, WorkerReplacement::AutomaticUpgrade)
                    .is_empty(),
                safe_to_replace_for(facts, harness, WorkerReplacement::AutomaticUpgrade),
                "{harness:?} {facts:?}"
            );
        }
    }
}

#[test]
fn every_way_of_being_busy_is_work_in_flight() {
    let quiet = ActivityFacts {
        goal_synchronized: true,
        background_work_known: Some(true),
        ..ActivityFacts::default()
    };
    assert!(is_quiet(&quiet));
    assert!(classify(&quiet).is_idle());
    assert!(safe_to_replace(&quiet, HarnessKind::Codex));
    assert!(safe_to_replace(&quiet, HarnessKind::Kimi));

    // Rows where the session is doing something: it holds work *and* its
    // state says so.
    type MakeBusy = fn(&mut ActivityFacts);
    let doing: Vec<(&str, MakeBusy)> = vec![
        ("a prompt is in flight", |facts| {
            facts.prompt_started_at_ms = Some(NOW)
        }),
        ("the harness started a turn", |facts| {
            facts.harness_turn_started_at_ms = Some(NOW)
        }),
        ("a close is in progress", |facts| {
            facts.execution = RelayExecutionState::Closing
        }),
        ("a tool call is open", |facts| {
            facts.tools_in_flight = vec![tool("bash", NOW)]
        }),
        ("a background command is running", |facts| {
            facts.background_commands = 1
        }),
        ("a user shell is open", |facts| facts.active_user_shells = 1),
        ("a goal is running", |facts| facts.goal_running = true),
    ];
    // Rows where the session holds work without doing anything right now. Its
    // state is idle and it is still not safe to kill the worker: these are
    // separate questions and this is where they legitimately differ.
    let holding: Vec<(&str, MakeBusy)> = vec![
        // A bare running flag is the projection lagging behind a turn that
        // has ended. It is not enough to claim the agent is working, and far
        // too much to ignore when deciding whether to kill the worker.
        ("the execution flag says running", |facts| {
            facts.execution = RelayExecutionState::Running
        }),
        ("a command is queued", |facts| facts.queued_commands = 1),
        ("an agent terminal is open", |facts| {
            facts.active_agent_terminals = 1
        }),
        ("a goal resume is pending", |facts| {
            facts.goal_pending_resume = true
        }),
        ("a goal decision is waiting", |facts| {
            facts.goal_decision = true
        }),
        ("the ACP session is not open yet", |facts| {
            facts.acp_ready = Some(false)
        }),
        ("provider background work is unknown", |facts| {
            facts.background_work_known = Some(false)
        }),
    ];
    for (reason, make_busy) in doing.iter().chain(holding.iter()) {
        let mut facts = quiet.clone();
        make_busy(&mut facts);
        assert!(has_work_in_flight(&facts), "{reason}");
        assert!(!is_quiet(&facts), "{reason}");
        assert!(!safe_to_replace(&facts, HarnessKind::Claude), "{reason}");
    }
    for (reason, make_busy) in &doing {
        let mut facts = quiet.clone();
        make_busy(&mut facts);
        assert!(!classify(&facts).is_idle(), "{reason}");
    }
    for (reason, make_busy) in &holding {
        let mut facts = quiet.clone();
        make_busy(&mut facts);
        assert!(
            classify(&facts).is_idle(),
            "nothing is running, so the session reads idle even though it still holds work: {reason}"
        );
    }

    // A held barrier is the one reason `is_quiet` refuses that is not itself
    // work: a caller already holding one asks whether anything else is.
    let mut latched = quiet.clone();
    latched.checkpoint_barrier = true;
    assert!(!is_quiet(&latched));
    assert!(!has_work_in_flight(&latched));
}

/// A running flag needs something live to corroborate it, because the durable
/// projection can lag behind a turn that has already ended. With corroboration
/// the session is working; without it the flag alone proves nothing.
// Hard-won: 52aba5d: a stale running flag made a restarted worker appear idle and eligible for destructive replacement.
#[test]
fn a_running_flag_alone_is_not_a_running_turn() {
    let flag_only = ActivityFacts {
        execution: RelayExecutionState::Running,
        ..ActivityFacts::default()
    };
    assert!(classify(&flag_only).is_idle());
    assert!(
        has_work_in_flight(&flag_only),
        "but it is still not safe to kill"
    );
    // The phase a session reports keeps naming the flag, so nothing that read
    // `chat_phase` before reads something weaker now.
    assert_eq!(chat_phase(&flag_only), RelayExecutionState::Running);

    for corroboration in [
        |facts: &mut ActivityFacts| facts.current_step_started_at_ms = Some(NOW),
        |facts: &mut ActivityFacts| facts.goal_running = true,
        |facts: &mut ActivityFacts| facts.prompt_started_at_ms = Some(NOW),
    ] {
        let mut facts = flag_only.clone();
        corroboration(&mut facts);
        assert!(classify(&facts).is_working(), "{facts:?}");
        assert_eq!(chat_phase(&facts), RelayExecutionState::Running);
    }

    // And a live turn the flag has not caught up with still reports running.
    let lagging = ActivityFacts {
        execution: RelayExecutionState::Idle,
        harness_turn_started_at_ms: Some(NOW),
        ..ActivityFacts::default()
    };
    assert_eq!(chat_phase(&lagging), RelayExecutionState::Running);
}

/// A newer worker may publish a state this build does not know. Failing to
/// deserialize it would drop the whole snapshot and take every other fact in
/// it with it, so an unknown state lands on a cautious value instead.
#[test]
fn an_unrecognized_published_state_is_cautious_rather_than_fatal() {
    let from_the_future = serde_json::json!({"state": "compacting", "started_at_ms": 12_345_i64});
    let state: ActivityState =
        serde_json::from_value(from_the_future).expect("an unknown state must still deserialize");
    assert_eq!(state, ActivityState::Unrecognized);
    assert!(!state.is_idle());
    assert!(state.is_working());
    assert!(state.is_computing(false, false));
    assert!(!state.is_computing(true, false));
    assert!(state.has_work_in_flight());
    assert_eq!(state.chat_phase(), RelayExecutionState::Running);

    // And a state this build does know still round-trips unchanged.
    let known = ActivityState::Tool {
        tool_call_id: "bash".into(),
        started_at_ms: 7,
        last_activity_at_ms: Some(5),
    };
    let text = serde_json::to_string(&known).expect("serialize");
    assert_eq!(
        serde_json::from_str::<ActivityState>(&text).expect("round trip"),
        known
    );
}

#[test]
fn checkpoint_blocker_asks_only_about_provider_owned_work() {
    // A turn does not make a held barrier's cut wrong; it is a reason not to
    // start one, which `routine_checkpoint_wait` answers.
    let working = ActivityFacts {
        execution: RelayExecutionState::Running,
        goal_synchronized: true,
        background_work_known: Some(true),
        ..ActivityFacts::default()
    };
    assert_eq!(checkpoint_blocker(&working, HarnessKind::Claude), None);
    assert!(has_work_in_flight(&working));

    let unsynchronized_codex = ActivityFacts {
        goal_synchronized: false,
        ..ActivityFacts::default()
    };
    assert!(checkpoint_blocker(&unsynchronized_codex, HarnessKind::Codex).is_some());
    assert_eq!(
        checkpoint_blocker(&unsynchronized_codex, HarnessKind::Claude),
        None
    );

    let unknown_kimi = ActivityFacts {
        background_work_known: None,
        ..ActivityFacts::default()
    };
    assert!(checkpoint_blocker(&unknown_kimi, HarnessKind::Kimi).is_some());

    let busy_kimi = ActivityFacts {
        background_work_known: Some(true),
        background_commands: 1,
        ..ActivityFacts::default()
    };
    assert!(checkpoint_blocker(&busy_kimi, HarnessKind::Kimi).is_some());
}

/// A routine checkpoint waits for everything that holds work, not only for
/// provider-owned work. A Claude session whose agent left a background shell
/// running has no provider blocker at all, and it still has to wait: that gap
/// is what let the recovery coordinator start a copy every second that the
/// barrier then deferred.
// Hard-won: 670a5bb: recovery-copy work looped for hours and filled disk because checkpoint admission ignored provider work.
#[test]
fn a_routine_checkpoint_waits_for_provider_work_and_for_work_in_flight() {
    let quiet = ActivityFacts {
        goal_synchronized: true,
        background_work_known: Some(true),
        ..ActivityFacts::default()
    };
    for harness in [HarnessKind::Claude, HarnessKind::Codex, HarnessKind::Kimi] {
        assert_eq!(
            routine_checkpoint_wait(&quiet, harness),
            None,
            "{harness:?}"
        );
    }

    let background_shell = ActivityFacts {
        background_commands: 1,
        ..quiet.clone()
    };
    assert_eq!(
        checkpoint_blocker(&background_shell, HarnessKind::Claude),
        None
    );
    assert_eq!(
        routine_checkpoint_wait(&background_shell, HarnessKind::Claude),
        Some(CheckpointWait::WorkInFlight)
    );

    // Provider-owned work is named, so the deferral can say what it waits for.
    let background_agent = ActivityFacts {
        background_commands: 1,
        ..quiet.clone()
    };
    assert!(matches!(
        routine_checkpoint_wait(&background_agent, HarnessKind::Kimi),
        Some(CheckpointWait::ProviderWork(reason)) if reason.contains("background agents")
    ));

    // A stopped worker holds nothing, so there is nothing to wait for.
    let closed = ActivityFacts {
        execution: RelayExecutionState::Closed,
        background_commands: 1,
        ..quiet
    };
    assert_eq!(routine_checkpoint_wait(&closed, HarnessKind::Kimi), None);
}

/// A session nobody can see reports no silence age.
///
/// The daemon losing sight of a worker says nothing about whether the harness
/// is talking, and presenting a disconnection as harness silence would send a
/// reader to cancel a turn that is running perfectly well.
#[test]
fn a_disconnected_session_reports_no_silence_age() {
    let unknown = while_disconnected(
        MaterializedExecutionState::Running {
            started_at_ms: NOW - 5 * MINUTE as i64,
        },
        Some(NOW),
    );
    assert!(unknown.is_working(), "{unknown:?}");
    assert_eq!(unknown.silent_for_ms(NOW), None);
    assert_eq!(silence_note(&unknown, NOW), None);
}

// Hard-won: #1611: worker replacement could treat unreported or inferred-idle Antigravity tasks as settled.
#[test]
fn antigravity_replacement_waits_for_an_authoritative_empty_task_inventory() {
    use crate::relay::{BackgroundCommand, RelaySnapshot};

    let harness = HarnessKind::Antigravity;
    let mut state = RelaySnapshot::new("antigravity".into()).operational_state();
    state.execution = RelayExecutionState::Idle;
    state.acp_ready = Some(true);
    // A pre-tracking worker leaves the field absent even when a job is live.
    // Only an automatic binary upgrade requires a reported inventory.
    assert!(!state.safe_to_replace_for(harness, WorkerReplacement::AutomaticUpgrade));
    assert!(state.safe_to_replace(harness));
    assert!(state.safe_to_move(harness, MovePurpose::Manual));
    assert!(state.safe_to_move(harness, MovePurpose::QuotaRetry));

    state.background_work_known = Some(true);
    state.inferred_idle_since_ms = Some(NOW);
    state.background_needed = Some(false);
    state.background_commands.push(BackgroundCommand {
        id: "terminal:leftover".into(),
        command: "sleep infinity".into(),
        started_at_ms: NOW - 1,
        can_stop: true,
    });
    assert!(state.activity_state().is_idle());
    assert!(state.safe_to_replace(harness));
    state.activity = Some(ActivityState::Idle {
        since_ms: Some(NOW),
    });
    state
        .background_commands
        .push(BackgroundCommand::antigravity(
            "task-70",
            NOW,
            "build".into(),
        ));
    assert!(matches!(
        state.activity_state(),
        ActivityState::Background {
            started_at_ms: Some(NOW)
        }
    ));
    assert!(state.has_work_in_flight());
    assert!(!state.safe_to_replace(harness));
    assert!(!state.safe_to_replace_for(harness, WorkerReplacement::AutomaticUpgrade));
    // The daemon's quota check is published over the worker's state.
    state.activity = Some(ActivityState::CheckingQuota);
    // Hard-won: #1643: the native-task override hid the daemon's CheckingQuota behind Background.
    assert_eq!(state.activity_state(), ActivityState::CheckingQuota);

    // Losing the observation is not evidence that the task finished.
    state.background_commands.truncate(1);
    state.background_work_known = Some(false);
    assert!(!state.safe_to_replace(harness));
    assert!(!state.safe_to_replace_for(harness, WorkerReplacement::AutomaticUpgrade));

    state.background_work_known = Some(true);
    assert!(state.safe_to_replace_for(harness, WorkerReplacement::AutomaticUpgrade));
}

#[test]
fn inferred_idle_preserves_owned_background_work_and_foreground_precedence() {
    let mut facts = ActivityFacts {
        background_commands: 4,
        inferred_idle_since_ms: Some(100),
        ..Default::default()
    };
    assert_eq!(
        classify(&facts),
        ActivityState::Idle {
            since_ms: Some(100)
        }
    );
    assert!(has_work_in_flight(&facts));
    assert!(!is_quiet(&facts));
    assert!(!safe_to_replace(&facts, HarnessKind::Claude));
    facts.active_user_shells = 1;
    assert!(matches!(classify(&facts), ActivityState::Background { .. }));
    facts.active_user_shells = 0;
    facts.prompt_started_at_ms = Some(200);
    assert!(matches!(classify(&facts), ActivityState::Turn { .. }));
    facts.prompt_started_at_ms = None;
    facts.goal_running = true;
    assert!(!classify(&facts).is_idle());
    facts.goal_running = false;
    facts.capacity_retry_armed = true;
    assert!(!classify(&facts).is_idle());
}

/// Launch finding R5-10: "Smoke test passed in 2 second(s)." A duration
/// agrees its unit with the count, as every counted noun does since C-12.
// Hard-won: 25c6af8: user-facing durations paired counts with the wrong noun forms, including “2 second(s)”.
#[test]
fn a_duration_agrees_its_unit_with_the_count() {
    assert_eq!(describe_duration(1_000), "1 second");
    assert_eq!(describe_duration(2_400), "2 seconds");
    assert_eq!(describe_duration(0), "0 seconds");
    assert_eq!(describe_duration(90_000), "about 1 minute");
    assert_eq!(describe_duration(11 * MINUTE), "about 11 minutes");
}

// --- the layered quiet rule -------------------------------------------------

// Hard-won: 295a3f8: upgrade admission killed a Claude notification turn in the task-settle gap.
#[test]
fn a_settled_background_task_is_an_imminent_turn_for_the_window() {
    let now = 5_000_000;
    let facts = ActivityFacts {
        task_settled_at_ms: Some(now - 1_000),
        ..ActivityFacts::default()
    };
    assert!(turn_imminent(&facts, now));
    assert_eq!(
        quiet_at(&facts, now),
        Quiet::No("background task settled; its notification turn is about to start")
    );
    assert!(has_work_in_flight_at(&facts, now));
    // The window closes on its own.
    assert!(!turn_imminent(&facts, now + IMMINENT_TURN_WINDOW_MS + 1));
    assert_eq!(
        quiet_at(&facts, now + IMMINENT_TURN_WINDOW_MS + 1),
        Quiet::Yes
    );
    // Once the turn the settle promised has opened, the turn itself is the
    // reason, and the settle no longer counts on its own.
    let turned = ActivityFacts {
        harness_turn_started_at_ms: Some(now),
        ..facts.clone()
    };
    assert!(!turn_imminent(&turned, now));
    assert_eq!(quiet_at(&turned, now), Quiet::No("turn in flight"));
    // A settle in the future (clock skew) does not count either.
    let skewed = ActivityFacts {
        task_settled_at_ms: Some(now + 10_000),
        ..ActivityFacts::default()
    };
    assert!(!turn_imminent(&skewed, now));
}

#[test]
fn jev_may_discharge_leftover_processes_but_never_a_turn_or_a_shell() {
    let now = 5_000_000;
    let leftover = ActivityFacts {
        background_commands: 1,
        background_started_at_ms: Some(now - 60_000),
        ..ActivityFacts::default()
    };
    assert_eq!(quiet_at(&leftover, now), Quiet::No("background work"));
    assert_eq!(
        quiet_at(
            &ActivityFacts {
                background_needed: Some(true),
                ..leftover.clone()
            },
            now
        ),
        Quiet::No("background work")
    );
    let unneeded = ActivityFacts {
        background_needed: Some(false),
        ..leftover.clone()
    };
    assert_eq!(quiet_at(&unneeded, now), Quiet::Yes);
    assert!(!has_work_in_flight_at(&unneeded, now));
    assert!(matches!(classify(&unneeded), ActivityState::Idle { .. }));
    assert!(!driver_present(&unneeded));
    // An agent terminal is judged with the commands; a user's shell is not.
    assert_eq!(
        quiet_at(
            &ActivityFacts {
                active_agent_terminals: 1,
                ..unneeded.clone()
            },
            now
        ),
        Quiet::Yes
    );
    assert_eq!(
        quiet_at(
            &ActivityFacts {
                active_user_shells: 1,
                ..unneeded.clone()
            },
            now
        ),
        Quiet::No("user shell open")
    );
    // Observed turn facts outrank the judgment.
    assert_eq!(
        quiet_at(
            &ActivityFacts {
                tools_in_flight: vec![InFlightToolCall {
                    tool_call_id: "t".into(),
                    title: None,
                    status: ToolCallStatus::Pending,
                    started_at_ms: now - 1_000,
                }],
                ..unneeded.clone()
            },
            now
        ),
        Quiet::No("tool call in flight")
    );
    assert_eq!(
        quiet_at(
            &ActivityFacts {
                task_settled_at_ms: Some(now - 500),
                ..unneeded.clone()
            },
            now
        ),
        Quiet::No("background task settled; its notification turn is about to start")
    );
    assert_eq!(
        quiet_at(
            &ActivityFacts {
                queued_commands: 1,
                ..unneeded.clone()
            },
            now
        ),
        Quiet::No("queued command")
    );
    assert_eq!(
        quiet_at(
            &ActivityFacts {
                goal_running: true,
                ..unneeded.clone()
            },
            now
        ),
        Quiet::No("turn in flight")
    );
    // A held barrier is not work, but it is not "quiet" either.
    assert_eq!(
        quiet_at(
            &ActivityFacts {
                checkpoint_barrier: true,
                ..unneeded.clone()
            },
            now
        ),
        Quiet::Barrier
    );
    assert!(!is_quiet(&ActivityFacts {
        checkpoint_barrier: true,
        ..ActivityFacts::default()
    }));
}

// Hard-won: #1498: idle goal intent blocked worker replacement and Move.
#[test]
fn durable_goal_intent_allows_replacement_without_discarding_actual_work() {
    let goal = ActivityFacts {
        goal_active: true,
        goal_synchronized: true,
        background_work_known: Some(true),
        ..ActivityFacts::default()
    };
    assert_eq!(classify(&goal), ActivityState::Goal);
    assert!(!classify(&goal).has_work_in_flight());
    assert!(driver_present(&goal));
    assert!(!has_work_in_flight(&goal));
    assert!(is_quiet(&goal));
    for harness in [HarnessKind::Claude, HarnessKind::Codex, HarnessKind::Kimi] {
        assert!(safe_to_replace(&goal, harness));
        assert!(safe_to_move(&goal, harness, MovePurpose::Manual));
        assert_eq!(routine_checkpoint_wait(&goal, harness), None);
        assert!(
            replacement_blockers(&goal, harness, WorkerReplacement::AutomaticUpgrade).is_empty()
        );
    }
    type AddWork = fn(&mut ActivityFacts);
    let work: &[AddWork] = &[
        |f| f.goal_running = true,
        |f| f.goal_pending_resume = true,
        |f| f.goal_decision = true,
        |f| f.prompt_started_at_ms = Some(NOW),
        |f| f.tools_in_flight = vec![tool("bash", NOW)],
        |f| f.background_commands = 1,
        |f| f.acp_ready = Some(false),
        |f| f.background_work_known = Some(false),
        |f| f.capacity_retry_armed = true,
    ];
    for add_work in work {
        let mut busy = goal.clone();
        add_work(&mut busy);
        assert!(has_work_in_flight(&busy), "{busy:?}");
        assert!(!safe_to_replace(&busy, HarnessKind::Codex), "{busy:?}");
        assert!(
            !safe_to_move(&busy, HarnessKind::Codex, MovePurpose::QuotaRetry),
            "{busy:?}"
        );
        assert!(
            routine_checkpoint_wait(&busy, HarnessKind::Codex).is_some(),
            "{busy:?}"
        );
    }
    let running = ActivityFacts {
        goal_running: true,
        ..goal.clone()
    };
    assert!(matches!(classify(&running), ActivityState::Turn { .. }));
    assert!(classify(&running).has_work_in_flight());
    let queued = ActivityFacts {
        queued_commands: 1,
        ..goal.clone()
    };
    assert!(has_work_in_flight(&queued));
    assert!(!safe_to_replace(&queued, HarnessKind::Codex));
    assert!(!safe_to_move(
        &queued,
        HarnessKind::Codex,
        MovePurpose::Manual
    ));
    assert!(routine_checkpoint_wait(&queued, HarnessKind::Codex).is_some());
    assert!(!safe_to_move(
        &queued,
        HarnessKind::Codex,
        MovePurpose::QuotaRetry
    ));
    let closed = ActivityFacts {
        execution: RelayExecutionState::Closed,
        goal_running: true,
        ..goal.clone()
    };
    assert!(!driver_present(&closed));
    let unknown = ActivityFacts {
        goal_synchronized: false,
        ..goal
    };
    assert!(!safe_to_replace(&unknown, HarnessKind::Codex));
    assert!(routine_checkpoint_wait(&unknown, HarnessKind::Codex).is_some());
}
