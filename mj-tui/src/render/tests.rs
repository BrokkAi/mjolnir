use std::collections::BTreeMap;

use crossterm::event::{KeyCode, MouseButton, MouseEventKind};
use ratatui::Terminal;
use ratatui::backend::TestBackend;
use ratatui::style::Color;

use mj_core::config::{Config, HarnessKind, TargetTemplate};
use mj_core::state::{
    MaterializedExecutionState, STATE_VERSION, SessionState, State, TranscriptBody,
};

use mj_chat::selection::SurfaceId;
use mj_client::quota::{API_LABEL, NOT_REPORTED_LABEL, ProfileQuota, QuotaWindow};
use mj_core::targets::{DeploymentCapacityUsage, ProvisionStage};

use super::*;
use crate::test_support::*;

use crate::ingest::SessionDetail;
use crate::{DashboardAction, DashboardState, Focus, SessionOperationKind};

fn session_metadata_text(
    session: &SessionRecord,
    detail: Option<&SessionDetail>,
    operation: Option<&SessionOperationDisplay>,
    now_epoch_seconds: u64,
    config: &Config,
) -> String {
    session_activity_line(
        "",
        session,
        detail,
        &[],
        false,
        false,
        crate::AttentionLevel::Idle,
        None,
        0,
        operation,
        now_epoch_seconds,
        &session_target_label(&State::default(), session, operation, config),
        session_permission_badge(session, operation, config),
        None,
        120,
        false,
    )
    .to_string()
}

fn minimize_all_panes(dashboard: &mut DashboardState) {
    for pane in [
        SupportPane::Sessions,
        SupportPane::Targets,
        SupportPane::Quota,
    ] {
        dashboard.set_pane_size(pane, PaneSize::Minimized);
    }
}

fn append_golden_state(
    output: &mut String,
    label: &str,
    width: u16,
    height: u16,
    lines: &[String],
) {
    output.push_str(&format!("=== {label} ({width}x{height}) ===\n"));
    output.push_str(&lines.join("\n"));
    output.push('\n');
}

fn append_golden_value(output: &mut String, label: &str, value: impl std::fmt::Debug) {
    output.push_str(&format!("{label}: {value:?}\n"));
}

fn append_dashboard_golden(
    output: &mut String,
    label: &str,
    width: u16,
    height: u16,
    dashboard: &mut DashboardState,
) {
    let lines = drawn(dashboard, width, height);
    append_golden_state(output, label, width, height, &lines);
}

fn clear_session_activity(dashboard: &mut DashboardState, session_id: &str) {
    crate::test_support::serve_attention(
        dashboard,
        &[session_id],
        mj_core::attention::SessionAttention::Idle,
    );
    let detail = dashboard
        .session_details
        .get_mut(session_id)
        .expect("the session detail is present");
    detail.current_turn_started_at = None;
    detail.activity = Default::default();
}

#[test]
fn pending_questions_mark_the_session_and_minimized_navigator() {
    let mut dashboard = dashboard_with_session(running_session());
    dashboard
        .state
        .sessions
        .get_mut("session-1")
        .unwrap()
        .session_title_override = Some("長いセッション名のテスト".repeat(4));
    let mut session = materialized_session_for("session-1", Vec::new());
    session.pending_elicitations = vec![
        mj_core::elicitation::ElicitationRequest::from_acp_params(
            "request-1",
            serde_json::json!({
                "mode": "form",
                "sessionId": "session-1",
                "message": "Choose a path",
                "requestedSchema": {
                    "type": "object",
                    "properties": {
                        "path": {"type": "string"}
                    }
                }
            }),
        )
        .expect("valid test question"),
    ];
    dashboard.apply_materialized_session(&session);
    crate::test_support::serve_attention(
        &mut dashboard,
        &["session-1"],
        mj_core::attention::SessionAttention::NeedsInput,
    );

    let mut foreign = running_session();
    foreign.id = "foreign-session".into();
    foreign.workspace_id = "other-workspace".into();
    let pending_elicitations = dashboard.session_details["session-1"]
        .pending_elicitations
        .clone();
    dashboard.session_details.insert(
        foreign.id.clone(),
        SessionDetail {
            pending_elicitations,
            ..SessionDetail::default()
        },
    );
    dashboard.state.sessions.insert(foreign.id.clone(), foreign);
    assert_eq!(
        dashboard.sessions_attention_summary(),
        Some((crate::AttentionLevel::Waiting, 1))
    );

    let expanded = drawn(&mut dashboard, 120, 30).join("\n");
    assert!(expanded.contains("Question"), "{expanded}");

    minimize_all_panes(&mut dashboard);
    let minimized = drawn(&mut dashboard, 120, 40).join("\n");
    assert!(minimized.contains("Question"), "{minimized}");
    assert!(
        minimized.contains("Sessions [?1]") || minimized.contains("?1"),
        "{minimized}"
    );
}

#[test]
fn drawing_the_dashboard_registers_each_pane_interior_for_selection() {
    let mut dashboard = dashboard_with_session(running_session());
    let mut terminal = Terminal::new(TestBackend::new(120, 30)).expect("terminal");

    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .expect("draw dashboard");

    let panes = dashboard.pane_areas.expect("dashboard pane hitboxes");
    let surfaces = dashboard.frame_surfaces();
    for (index, pane) in panes.iter().enumerate() {
        let id = SurfaceId::DashboardPane(index as u8);
        let surface = surfaces
            .surface(id)
            .unwrap_or_else(|| panic!("pane {index} registered"));
        assert_eq!(surface.rect, crate::widgets::bordered_content(*pane));
        assert_eq!(
            surfaces
                .surface_at(surface.rect.x, surface.rect.y)
                .map(|surface| surface.id),
            Some(id)
        );
    }
    // The border rows and the scrollbar column stay out of every surface,
    // so a selection can never pick up their glyphs.
    assert!(surfaces.surface_at(panes[0].x, panes[0].y).is_none());
    assert!(
        surfaces
            .surface_at(panes[0].right() - 1, panes[0].y + 1)
            .is_none()
    );
}

#[test]
fn an_open_dialog_registers_its_body_and_list_above_the_panes() {
    let mut dashboard = dashboard_with_session(stopped_session());
    dashboard.show_resume_dialog(1, Vec::new());
    let mut terminal = Terminal::new(TestBackend::new(120, 30)).expect("terminal");

    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .expect("draw resume dialog");

    let surfaces = dashboard.frame_surfaces();
    let body = surfaces.surface(SurfaceId::ModalBody).expect("dialog body");
    let list = surfaces
        .surface(SurfaceId::ResumeList)
        .expect("session list");
    // The dialog covers the panes, and its list covers the dialog.
    assert_eq!(
        surfaces
            .surface_at(body.rect.x, body.rect.y)
            .map(|surface| surface.id),
        Some(SurfaceId::ModalBody)
    );
    assert_eq!(
        surfaces
            .surface_at(list.rect.x, list.rect.y)
            .map(|surface| surface.id),
        Some(SurfaceId::ResumeList)
    );
    // Away from the popup the panes underneath still own their cells:
    // the dialog covers them, it does not clear them.
    let sessions = surfaces
        .surface(SurfaceId::DashboardPane(0))
        .expect("sessions pane");
    assert_eq!(
        surfaces
            .surface_at(sessions.rect.x, sessions.rect.y)
            .map(|surface| surface.id),
        Some(SurfaceId::DashboardPane(0))
    );
}

#[test]
fn unanswered_user_line_stays_bright_and_shows_the_latest_agent_activity() {
    let mut dashboard = dashboard_with_session(running_session());
    let mut transcript = numbered_conversation(1);
    transcript.push(transcript_item(
        3,
        TranscriptBody::User {
            content: vec![serde_json::json!({
                "type": "text",
                "text": "unanswered follow-up"
            })],
        },
    ));
    transcript.push(thought(4, "Checking the workspace"));
    apply_materialized_transcript(&mut dashboard, transcript);
    let mut terminal = Terminal::new(TestBackend::new(120, 30)).expect("terminal");

    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .expect("draw dashboard");
    let buffer = terminal.backend().buffer();
    let lines = buffer_lines(buffer);
    let rendered = lines.join("\n");

    assert!(rendered.contains("Checking the workspace"));
    assert!(!rendered.contains("You: unanswered follow-up"));
    assert!(!rendered.contains("answer 0"));
    let (user_row, user_line) = lines
        .iter()
        .enumerate()
        .find(|(_, line)| line.contains("Checking the workspace"))
        .expect("current activity line");
    let user_column = cell_column(user_line, "Checking the workspace");
    assert_ne!(
        buffer[(buffer.area.x + user_column, buffer.area.y + user_row as u16)].fg,
        theme::palette().muted
    );
}

/// RCL-2 (2026-09-29): a minimized Sessions pane swaps its title for the
/// attention count when the title is narrow. A filter in force must still show
/// on it: the label gives way first, and the clear chip stays.
// Hard-won: daa8f51d: With the Sessions pane minimized, the compact attention title dropped the active filter and its clear chip.
#[test]
fn a_narrow_sessions_title_with_attention_keeps_the_filter_clear_chip() {
    use crate::AttentionLevel;
    use mj_core::config::SymbolSet;

    for (symbols, close) in [(SymbolSet::Unicode, '×'), (SymbolSet::Ascii, 'x')] {
        theme::with_symbols(symbols, || {
            let badge = Some((AttentionLevel::Waiting, 1));
            let mut saw_label = false;
            for width in 14..=60u16 {
                let title = sessions_title_with_attention("/needle", width, badge, true, true);
                let text = title.line.to_string();
                let budget = usize::from(pane_title_content_width(width, true));
                if text.chars().count() > budget {
                    // Only the base title may overflow, and it is the one that
                    // truncates its own label; it still ends with the chip.
                    assert!(text.contains(close), "{symbols:?} {width}: {text:?}");
                    continue;
                }
                // The full form puts the attention suffix after the chip.
                assert!(
                    text.contains(&format!(" {close} ")),
                    "{symbols:?} {width}: {text:?}"
                );
                let chip = usize::from(title.clear_chip.expect("chip has room"));
                assert!(
                    text.chars()
                        .skip(chip)
                        .collect::<String>()
                        .starts_with(&format!(" {close} ")),
                    "{symbols:?} {width}: {text:?}"
                );
                saw_label |= text.contains("/n");
            }
            assert!(saw_label, "{symbols:?}: some width keeps part of the label");
            let none = sessions_title_with_attention("", 20, badge, true, false);
            assert!(!none.line.to_string().contains(close), "no filter, no chip");
        });
    }
}

/// The drawn Sessions pane shows the chip on its title row exactly while a
/// filter is in force, with the state label and, given the room, the hidden
/// count before it.
#[test]
fn pane_size_controls_are_styled_registered_and_clickable_without_moving_focus() {
    let mut dashboard = dashboard_with_session(running_session());
    dashboard.workspace_name = "workspace".into();
    let mut terminal = Terminal::new(TestBackend::new(120, 40)).expect("terminal");
    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .expect("draw controls");

    // With no cards Notifications is minimized and offers no size controls.
    assert!(
        dashboard
            .pane_size_control_areas
            .iter()
            .all(|(pane, _, _)| *pane != SupportPane::Notifications)
    );
    let expected_control_count = [
        SupportPane::Sessions,
        SupportPane::Targets,
        SupportPane::Quota,
    ]
    .into_iter()
    .map(|pane| {
        if dashboard.pane_maximize_enabled(pane) {
            3
        } else {
            2
        }
    })
    .sum::<usize>();
    assert_eq!(
        dashboard.pane_size_control_areas.len(),
        expected_control_count
    );
    let buffer = terminal.backend().buffer();
    for pane in [
        SupportPane::Sessions,
        SupportPane::Targets,
        SupportPane::Quota,
    ] {
        let maximize_enabled = dashboard.pane_maximize_enabled(pane);
        let expected_sizes = [PaneSize::Minimized, PaneSize::Standard, PaneSize::Maximized]
            .into_iter()
            .filter(|size| *size != PaneSize::Maximized || maximize_enabled)
            .collect::<Vec<_>>();
        let controls = dashboard
            .pane_size_control_areas
            .iter()
            .copied()
            .filter(|(candidate, _, _)| *candidate == pane)
            .collect::<Vec<_>>();
        assert_eq!(controls.len(), expected_sizes.len());
        for ((_, size, area), expected_size) in controls.into_iter().zip(expected_sizes) {
            assert_eq!(size, expected_size);
            let cell = &buffer[(area.x + 1, area.y)];
            let glyph = match size {
                PaneSize::Minimized => "▁",
                PaneSize::Standard => "▄",
                PaneSize::Maximized => "□",
            };
            assert_eq!(cell.symbol(), glyph);
            if size == PaneSize::Standard {
                assert_eq!(Some(cell.bg), theme::active_control().bg);
                assert_eq!(cell.fg, theme::palette().accent);
                assert!(cell.modifier.contains(Modifier::BOLD));
            } else {
                assert_eq!(cell.bg, theme::palette().surface);
                assert_eq!(cell.fg, theme::palette().text);
            }
        }
    }

    dashboard.set_pane_size(SupportPane::Targets, PaneSize::Minimized);
    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .expect("draw minimized controls");
    let buffer = terminal.backend().buffer();
    let target_controls = dashboard
        .pane_size_control_areas
        .iter()
        .copied()
        .filter(|(pane, _, _)| *pane == SupportPane::Targets)
        .collect::<Vec<_>>();
    assert_eq!(target_controls.len(), 2);
    for ((_, size, area), (glyph, expected_size)) in target_controls
        .into_iter()
        .zip([("▁", PaneSize::Minimized), ("▄", PaneSize::Standard)])
    {
        assert_eq!(size, expected_size);
        assert_eq!(buffer[(area.x + 1, area.y)].symbol(), glyph);
    }
    let targets_area = dashboard.pane_areas.expect("pane areas")[1];
    assert_eq!(
        buffer[(targets_area.right() - 1, targets_area.y)].symbol(),
        "─"
    );

    dashboard.focus = Focus::Targets;
    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .expect("draw focused minimized controls");
    let focused_targets = buffer_lines(terminal.backend().buffer())
        .into_iter()
        .find(|line| line.contains("Targets"))
        .expect("focused Targets row");
    assert!(focused_targets.contains("─ Targets ▾ ──"));
    assert!(focused_targets.ends_with('─'));
    assert!(!focused_targets.contains('═'));
    dashboard.focus = Focus::Sessions;
    assert!(
        dashboard
            .pane_size_control_areas
            .iter()
            .all(|(pane, size, _)| *pane != SupportPane::Targets || *size != PaneSize::Maximized)
    );
    assert_eq!(dashboard.focus(), Focus::Sessions);
}

/// The band a row draws, derived exactly as the renderer derives it: the
/// shared attention ladder first, then the live-session colours.
fn band(detail: Option<&SessionDetail>, level: AttentionLevel, state: SessionState) -> Color {
    session_band_color(level, detail, state)
}

#[test]
fn summary_band_colors_prioritize_attention_activity_and_lifecycle() {
    let normal = SessionDetail {
        current_turn_started_at: Some(1),
        ..SessionDetail::default()
    };
    assert_eq!(
        band(
            Some(&normal),
            AttentionLevel::Working,
            SessionState::Running
        ),
        theme::palette().session_activity
    );

    let unread = SessionDetail {
        current_turn_started_at: Some(1),
        unread_agent_messages: 1,
        ..SessionDetail::default()
    };
    assert_eq!(
        band(
            Some(&unread),
            AttentionLevel::Working,
            SessionState::Running
        ),
        theme::palette().session_activity,
        "a running turn is activity, whatever is still unread"
    );

    let unread_idle = SessionDetail {
        unread_agent_messages: 1,
        ..SessionDetail::default()
    };
    assert_eq!(
        band(
            Some(&unread_idle),
            AttentionLevel::Unread,
            SessionState::Running
        ),
        theme::palette().session_attention,
        "a finished turn nobody has read wants a person"
    );

    let read_idle = SessionDetail::default();
    assert_eq!(
        band(
            Some(&read_idle),
            AttentionLevel::Idle,
            SessionState::Running
        ),
        theme::palette().session_idle
    );

    let foreground = SessionDetail {
        activity: mj_client::usage_format::SessionActivity {
            pursuing_goal: Default::default(),
            foreground_tool_started_at_ms: Some(1),
            ..mj_client::usage_format::SessionActivity::default()
        },
        ..SessionDetail::default()
    };
    assert_eq!(
        band(
            Some(&foreground),
            AttentionLevel::Working,
            SessionState::Running
        ),
        theme::palette().session_activity,
        "foreground work is not idle"
    );

    let unread_background = SessionDetail {
        unread_agent_messages: 1,
        activity: mj_client::usage_format::SessionActivity {
            pursuing_goal: Default::default(),
            background_commands: vec![mj_core::relay::BackgroundCommand {
                id: "test-background".into(),
                started_at_ms: 1,
                command: "cargo test".into(),
                can_stop: false,
            }],
            ..mj_client::usage_format::SessionActivity::default()
        },
        ..SessionDetail::default()
    };
    assert_eq!(
        band(
            Some(&unread_background),
            AttentionLevel::Working,
            SessionState::Running
        ),
        theme::palette().session_activity,
        "background work is still work, not something waiting on a person"
    );
    let read_background = SessionDetail {
        activity: unread_background.activity.clone(),
        ..SessionDetail::default()
    };
    assert_eq!(
        band(
            Some(&read_background),
            AttentionLevel::Working,
            SessionState::Running
        ),
        theme::palette().session_activity,
        "background work is not idle after it has been read"
    );

    let interrupted_idle = SessionDetail {
        unread_interruptions: 1,
        ..SessionDetail::default()
    };
    assert_eq!(
        band(
            Some(&interrupted_idle),
            AttentionLevel::Unread,
            SessionState::Running
        ),
        theme::palette().session_attention,
        "an unread interruption needs attention"
    );

    let interrupted_running = SessionDetail {
        current_turn_started_at: Some(1),
        unread_interruptions: 1,
        ..SessionDetail::default()
    };
    assert_eq!(
        band(
            Some(&interrupted_running),
            AttentionLevel::Working,
            SessionState::Running
        ),
        theme::palette().session_activity,
        "a running turn is activity, whatever is still unread"
    );

    let needs_input = SessionDetail {
        pending_elicitations: vec![
            mj_core::elicitation::ElicitationRequest::from_acp_params(
                "request-1",
                serde_json::json!({
                    "mode": "form",
                    "sessionId": "session-1",
                    "message": "Choose a path",
                    "requestedSchema": {
                        "type": "object",
                        "properties": {"path": {"type": "string"}}
                    }
                }),
            )
            .expect("valid test question"),
        ],
        ..SessionDetail::default()
    };
    assert_eq!(
        band(
            Some(&needs_input),
            AttentionLevel::Waiting,
            SessionState::Running
        ),
        theme::palette().session_attention,
        "pending input overrides the idle blue"
    );

    assert_eq!(
        band(
            Some(&read_idle),
            AttentionLevel::Working,
            SessionState::Provisioning
        ),
        theme::palette().session_activity,
        "provisioning is a lifecycle state, not a live idle session"
    );
    assert_eq!(
        band(
            Some(&read_idle),
            AttentionLevel::Failed,
            SessionState::Error
        ),
        theme::palette().session_error,
        "error overrides idle"
    );
    assert_eq!(
        band(None, AttentionLevel::Idle, SessionState::Running),
        theme::palette().session_activity,
        "unknown detail stays at the default"
    );

    assert_eq!(
        band(
            Some(&unread),
            AttentionLevel::Unreachable,
            SessionState::Running
        ),
        theme::palette().session_error,
        "an unreachable worker is red, overriding every other state"
    );
    assert_eq!(
        band(None, AttentionLevel::Unreachable, SessionState::Running),
        theme::palette().session_error
    );
}

#[test]
fn current_agent_excerpt_never_repeats_an_old_answer() {
    let waiting = SessionDetail {
        last_agent_message: Some("previous answer".into()),
        last_user_message: Some("new request".into()),
        ..SessionDetail::default()
    };
    assert_eq!(current_agent_excerpt(&waiting), None);

    let thinking = SessionDetail {
        last_agent_message: Some("previous answer".into()),
        last_user_message: Some("new request".into()),
        latest_agent_activity_after_last_user: Some("checking files".into()),
        ..SessionDetail::default()
    };
    assert_eq!(current_agent_excerpt(&thinking), Some("checking files"));

    let replying = SessionDetail {
        last_agent_message: Some("current answer".into()),
        last_user_message: Some("new request".into()),
        last_agent_message_follows_last_user: true,
        latest_agent_activity_after_last_user: Some("older thought".into()),
        ..SessionDetail::default()
    };
    assert_eq!(current_agent_excerpt(&replying), Some("current answer"));

    let old_only = SessionDetail {
        last_agent_message: Some("old answer".into()),
        ..SessionDetail::default()
    };
    assert_eq!(current_agent_excerpt(&old_only), None);
}

/// A long reply is rendered for its Sessions row once, not on every frame.
/// Later frames reuse its rows until the reply or the room for it changes,
/// and the rows are the reply's first two rows as a fresh rendering gives.
// Hard-won: 36763162: Long replies were wrapped and rendered repeatedly on every frame, slowing dashboard input as sessions accumulated.
#[test]
fn a_long_reply_is_rendered_for_its_session_row_once_across_frames() {
    let mut dashboard = dashboard_with_session(running_session());
    let id = dashboard.state.sessions.keys().next().unwrap().clone();
    let reply = |tag: &str| {
        (0..80)
            .map(|index| {
                format!(
                    "### {tag} finding {index}\n\n- the daemon publishes a revision and \
                     every waiter wakes to reload `file_{index}.rs`\n\n"
                )
            })
            .collect::<String>()
    };
    let set_reply = |dashboard: &mut DashboardState, text: &str| {
        let detail = dashboard.session_details.entry(id.clone()).or_default();
        detail.last_agent_message = Some(text.into());
        detail.last_agent_message_follows_last_user = true;
    };
    let renders =
        |dashboard: &DashboardState| dashboard.session_details[&id].output_preview.renders.get();
    // The rows a fresh rendering of `text` gives for the frame just drawn.
    let expected_rows = |dashboard: &DashboardState, text: &str| {
        let content_width = dashboard.pane_areas.expect("a drawn frame")[0].width - 2;
        let output_width = usize::from(content_width) - "  │".chars().count();
        mj_chat::chat::render_agent_message_head(&text.replace('\n', " "), output_width, 2)
            .iter()
            .map(|line| {
                line.spans
                    .iter()
                    .map(|span| span.content.as_ref())
                    .collect::<String>()
                    // A full row's ellipsis can fall past the pane's edge.
                    .trim_end_matches('…')
                    .to_owned()
            })
            .collect::<Vec<_>>()
    };

    let first = reply("first");
    set_reply(&mut dashboard, &first);
    let screen = drawn(&mut dashboard, 140, 40);
    let rows = expected_rows(&dashboard, &first);
    assert_eq!(rows.len(), 2);
    for row in &rows {
        assert!(
            screen.iter().any(|line| line.contains(row.as_str())),
            "{row:?} is on screen: {screen:#?}"
        );
    }
    for _ in 0..3 {
        assert_eq!(drawn(&mut dashboard, 140, 40), screen);
    }
    assert_eq!(renders(&dashboard), 1, "later frames reuse the rows");

    let second = reply("second");
    set_reply(&mut dashboard, &second);
    let screen = drawn(&mut dashboard, 140, 40).join("\n");
    assert_eq!(renders(&dashboard), 2, "a new reply is rendered again");
    for row in expected_rows(&dashboard, &second) {
        assert!(screen.contains(&row), "{row:?} is on screen: {screen}");
    }

    let screen = drawn(&mut dashboard, 200, 40).join("\n");
    assert_eq!(renders(&dashboard), 3, "a new width is rendered again");
    for row in expected_rows(&dashboard, &second) {
        assert!(screen.contains(&row), "{row:?} is on screen: {screen}");
    }
}

// Hard-won: 86ab9abd: A pending Muse question row showed the request_user_input tool name instead of the question text.
#[test]
fn a_pending_question_is_the_excerpt_instead_of_the_tool_name() {
    let asking = SessionDetail {
        latest_agent_activity_after_last_user: Some("request_user_input".into()),
        pending_elicitations: vec![crate::test_support::question("session-1")],
        ..SessionDetail::default()
    };
    assert_eq!(current_agent_excerpt(&asking), Some("Choose a path"));
}

/// Command search is the one hint worth more than any other, so it survives
/// every focus and every width squeeze.
/// A hint cut in half names a key that does not exist. Narrow terminals
/// therefore lose whole hints from the right, and never part of one.
/// A half-typed chord owns the footer: the reader needs the way out of it and
/// the key that lists the rest, not the hints they are part-way through.
/// Every hint in the footer, whichever separator it sits between.
fn footer_hints(footer: &str) -> Vec<String> {
    footer
        .split(theme::footer_group_separator())
        .flat_map(|group| group.split(theme::footer_separator()))
        .filter(|hint| !hint.is_empty())
        .map(ToOwned::to_owned)
        .collect()
}

/// The prefix label rides on the first chord hint, which is also the first
/// chord a narrow row gives up. The label must outlive it: a row reading
/// `: / ? palette` would say only `:` opens the palette.
// Hard-won: 22d10cb4: A narrow footer dropped the prefix label with the first chord and made the remaining shortcut look like a plain key.
#[test]
fn the_prefix_is_still_named_when_only_protected_chords_survive() {
    let mut dashboard = dashboard_with_session(running_session());
    dashboard.focus_sessions();
    let footer = combined_footer_text(&dashboard, 60);
    assert_eq!(footer, "Enter open │ ctrl+b then : / ? palette", "{footer}");
    assert!(
        !combined_footer_text(&dashboard, 200).contains("then : / ? palette"),
        "a wide row keeps the label on the first chord"
    );
}

/// The quota footer follows the action registered for Enter.
#[test]
fn the_quota_footer_says_enter_expands_the_pool() {
    let mut dashboard = dashboard_with_session(running_session());
    dashboard.focus = Focus::Quota;
    let footer = combined_footer_text(&dashboard, 200);
    assert!(footer.starts_with("Enter expand/collapse"), "{footer}");
    assert!(!footer.contains("edit profile"), "{footer}");
}

/// A-12: at every ordinary width and for every pane focus, the chord group
/// leads with the prefix, and the palette's `:` never follows a colon.
// Hard-won: 48c2a9ca: The composer footer dropped its chord-prefix label at narrower widths and presented prefix chords as plain keys.
#[test]
fn every_pane_footer_names_the_prefix_at_140_100_and_80_columns() {
    for focus in [
        Focus::Workspaces,
        Focus::Sessions,
        Focus::Quota,
        Focus::Targets,
    ] {
        let mut dashboard = dashboard_with_session(running_session());
        dashboard.focus = focus;
        for width in [140_u16, 100, 80] {
            let footer = combined_footer_text(&dashboard, width);
            let chord_group = footer
                .split(theme::footer_group_separator())
                .nth(1)
                .unwrap_or_else(|| panic!("{focus:?} {width}: {footer}"));
            assert!(
                chord_group.starts_with("ctrl+b then "),
                "{focus:?} {width}: {footer}"
            );
            assert!(
                footer.ends_with(": / ? palette"),
                "{focus:?} {width}: {footer}"
            );
            assert!(!footer.contains("then: :"), "{focus:?} {width}: {footer}");
        }
    }
}

/// The prefix chords give way before the pane's own hints, and palette aliases
/// remain visible after every other hint has been dropped. The pane group is
/// the short list of keys that work right here; the chord group is the long one
/// the palette holds in full, so the long one is what a narrow row gives up.
// Hard-won: 36fbf1f1: A 140-column footer kept chord hints while dropping the focused pane hints that teach its active controls.
#[test]
fn footer_drops_chord_hints_before_pane_hints_and_keeps_palette_longest() {
    let mut dashboard = dashboard_with_session(running_session());
    dashboard.set_deployment_capacity_targets(vec![test_capacity_target()]);
    dashboard.focus_sessions();

    let full = combined_footer_text(&dashboard, 200);
    assert!(
        footer_hints(&full).contains(&"Enter open".to_owned()),
        "{full}"
    );

    // Narrow enough to lose every chord, still wide enough for everything the
    // focused pane answers.
    let squeezed = combined_footer_text(&dashboard, 90);
    assert_eq!(
        squeezed,
        "Enter open · / search (filter a/b/w/i/d) · Tab pane │ ctrl+b then : / ? palette"
    );

    // Narrower still, the pane hints give way from the right as well, and the
    // prefix label stays on the first chord left standing.
    assert_eq!(
        combined_footer_text(&dashboard, 52),
        "Enter open │ ctrl+b then : / ? palette"
    );

    assert_eq!(combined_footer_text(&dashboard, 20), ": / ? palette");
    assert!(combined_footer_text(&dashboard, 6).is_empty());
    assert!(combined_footer_text(&dashboard, 5).is_empty());
    assert!(combined_footer_text(&dashboard, 0).is_empty());
}

/// The footer is generated from the same table the keyboard reads, so
/// pressing what it names must do what it says. This is the test that
/// makes the registry worth having.
// Hard-won: 7bd8ab16: Hand-written key, footer, and help mappings drifted, so the displayed command could disagree with dispatched behavior.
#[test]
fn every_footer_hint_dispatches_the_command_it_names() {
    for focus in [Focus::Sessions, Focus::Targets, Focus::Quota] {
        let mut dashboard = dashboard_with_session(running_session());
        dashboard.set_deployment_capacity_targets(vec![test_capacity_target()]);
        dashboard.begin_session_operation_at(
            "session-1".into(),
            SessionOperationKind::Launching,
            None,
            1_000,
        );
        dashboard.focus = focus;

        for id in crate::actions::available(&dashboard, None) {
            let spec = crate::actions::spec(id);
            let Some(word) = (spec.footer)(&dashboard) else {
                continue;
            };
            let Some(key_label) = dashboard.footer_key(id) else {
                continue;
            };
            let footer = combined_footer_text(&dashboard, 400);
            assert!(
                footer.contains(&format!("{key_label} {word}")),
                "{focus:?}: {footer} omits {:?}",
                spec.label
            );

            // Pressing the advertised key and dispatching the command it
            // names have to leave the surface in the same place.
            let mut pressed = dashboard_with_session(running_session());
            pressed.set_deployment_capacity_targets(vec![test_capacity_target()]);
            pressed.begin_session_operation_at(
                "session-1".into(),
                SessionOperationKind::Launching,
                None,
                1_000,
            );
            pressed.focus = focus;
            let mut dispatched = dashboard_with_session(running_session());
            dispatched.set_deployment_capacity_targets(vec![test_capacity_target()]);
            dispatched.begin_session_operation_at(
                "session-1".into(),
                SessionOperationKind::Launching,
                None,
                1_000,
            );
            dispatched.focus = focus;

            let keys = match spec.footer_group {
                crate::actions::FooterGroup::Chord => chord_keys(&pressed, id),
                crate::actions::FooterGroup::Pane => {
                    vec![key(spec
                        .pane_keys
                        .first()
                        .expect("a pane hint has a key")
                        .code)]
                }
            };
            let by_key = route(&mut pressed, &keys);
            let by_dispatch = dispatched.dispatch_command(id);
            assert_eq!(by_key, by_dispatch, "{focus:?}: {:?}", spec.label);
            assert_eq!(
                std::mem::discriminant(&pressed.mode),
                std::mem::discriminant(&dispatched.mode),
                "{focus:?}: {:?}",
                spec.label
            );
            assert_eq!(
                pressed.focus, dispatched.focus,
                "{focus:?}: {:?}",
                spec.label
            );
        }
    }
}

/// The empty band has two causes and they need different advice. Telling
/// someone there is no live session while the pane above lists one is a
/// plain lie.
// Hard-won: 465c6478: A live session existed but was not open, yet the empty prompt falsely said there was no live session.
#[test]
fn the_empty_prompt_distinguishes_no_session_from_no_conversation() {
    let mut empty = DashboardState::new(config(), State::default(), BTreeMap::new());
    let lines = drawn(&mut empty, 120, 44).join("\n");
    assert!(lines.contains("No live session"), "{lines}");
    assert!(
        lines.contains("ctrl+b c to create a session or ctrl+b g to find one"),
        "{lines}"
    );

    // A live session that simply is not open says so instead.
    let mut live = dashboard_with_session(running_session());
    let lines = drawn(&mut live, 120, 44).join("\n");
    assert!(lines.contains("No conversation open"), "{lines}");
    assert!(lines.contains("Enter on the one to open"), "{lines}");
    assert!(!lines.contains("No live session"), "{lines}");
    assert!(!lines.contains("Opening session"), "{lines}");
}

fn now_seconds() -> u64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap_or_default()
        .as_secs()
}

fn host_usage(cpu_percent: u8) -> mj_core::targets::DeploymentCapacityUsage {
    mj_core::targets::DeploymentCapacityUsage {
        ec2_instance_type: None,
        physical_memory: None,
        memory_pool: false,
        cpu_percent: Some(cpu_percent),
        memory_used_bytes: 1,
        memory_total_bytes: 4,
        logical_cores: 8,
        disk_total_bytes: Some(64),
        storage: Vec::new(),
    }
}

// Hard-won: quota review: a reading stamped with the current second rendered
// "refreshed 0s ago" or "1s ago" depending on whether a second passed before
// the frame; two hours back renders "2h ago" however long the test takes.
fn settled_refresh_time() -> u64 {
    now_seconds() - 2 * 3_600
}

/// A profile quota with `remaining` percent of its weekly window left.
fn weekly_quota(profile_id: &str, remaining: u8) -> ProfileQuota {
    ProfileQuota {
        account_identity_hash: None,

        paid_credits: None,
        monthly_price_usd: None,
        banked_resets: None,
        profile_id: profile_id.into(),
        harness: HarnessKind::Claude,
        windows: vec![QuotaWindow {
            label: "weekly".into(),
            remaining_percent: Some(remaining),
            duration_seconds: None,
            model_scope: None,
            used: None,
            limit: None,
            resets: None,
            resets_at_epoch_seconds: None,
        }],
        extra: None,
        error: None,
        refreshed_at_epoch_seconds: settled_refresh_time(),
        rate_limited_until_epoch_seconds: None,
        next_check_at_epoch_seconds: None,
    }
}

/// A profile quota reporting both windows, the way the subscription
/// harnesses do.
fn weekly_and_five_hour_quota(profile_id: &str, weekly: u8, five_hour: u8) -> ProfileQuota {
    let mut quota = weekly_quota(profile_id, weekly);
    quota.windows.push(QuotaWindow {
        label: "5h".into(),
        remaining_percent: Some(five_hour),
        duration_seconds: None,
        model_scope: None,
        used: None,
        limit: None,
        resets: None,
        resets_at_epoch_seconds: None,
    });
    quota
}

/// What a usage-priced harness reports: no window at all, and the API
/// label in place of one.
fn api_quota(profile_id: &str) -> ProfileQuota {
    ProfileQuota {
        account_identity_hash: None,

        paid_credits: None,
        monthly_price_usd: None,
        banked_resets: None,
        profile_id: profile_id.into(),
        harness: HarnessKind::Codex,
        windows: Vec::new(),
        extra: Some(API_LABEL.into()),
        error: None,
        refreshed_at_epoch_seconds: settled_refresh_time(),
        rate_limited_until_epoch_seconds: None,
        next_check_at_epoch_seconds: None,
    }
}

/// An agent that is idle but left a command running says so, in the wide
/// rows and in the minimized grid, from the one fact the daemon forwards.
// Hard-won: db2e99a5: Sessions that left a command running in the background were shown as idle across Mjolnir surfaces.
#[test]
fn background_work_reaches_both_session_row_forms() {
    let started_at_ms = i64::try_from(mj_core::clock::epoch_seconds()).unwrap() * 1_000 - 2_616_000;
    let activity = mj_client::usage_format::SessionActivity {
        dismiss_question_supported: false,
        pursuing_goal: Default::default(),
        checking_response: false,
        quota_recovery: None,
        capacity_retry: None,
        activity_turn_started_at_ms: None,
        prompt_in_flight: false,
        idle_since_ms: None,
        execution: None,
        harness_turn_started_at_ms: None,
        state: None,
        foreground_tool_started_at_ms: None,
        background_commands: vec![mj_core::relay::BackgroundCommand {
            id: "test-background".into(),
            started_at_ms,
            command: "cargo test".into(),
            can_stop: false,
        }],
        active_user_shells: Vec::new(),
    };

    let mut dashboard = dashboard_with_session(running_session());
    dashboard.focus_sessions();
    assert!(
        drawn(&mut dashboard, 120, 44)
            .iter()
            .any(|line| line.contains("No messages yet")),
        "an idle session with no current output keeps the output block stable"
    );

    dashboard.set_session_activity("session-1", activity.clone());
    dashboard
        .session_details
        .get_mut("session-1")
        .expect("session detail")
        .current_turn_started_at = None;
    let expanded = drawn(&mut dashboard, 120, 44);
    assert!(
        expanded
            .iter()
            .any(|line| line.contains("1 task") && line.contains("43m3")),
        "the expanded row: {expanded:?}"
    );

    let mut minimized = dashboard_with_session(running_session());
    minimized.set_session_activity("session-1", activity);
    minimize_all_panes(&mut minimized);
    let summary = drawn(&mut minimized, 120, 44).join("\n");
    assert!(summary.contains("1 task"), "{summary}");
    assert!(!summary.contains("You:"), "{summary}");
    assert!(!summary.contains("Agent:"), "{summary}");
}

/// Every expanded session is the same height, so the layout can be
/// computed from a count and rows never jitter as messages arrive. A
/// session with nothing to show still draws its two agent rows.
/// `projects` projects, `per_project` live sessions in each, laid out so
/// the minimized list has headings and enough sessions to scroll. Project
/// directories are zero-padded so they sort in the obvious order.
fn minimized_sessions_dashboard(projects: usize, per_project: usize) -> DashboardState {
    let mut sessions = mj_core::snapshot_map::SnapshotMap::new();
    let mut index = 0;
    for project in 0..projects {
        for _ in 0..per_project {
            let mut session = running_session();
            session.id = format!("session-{index:02}");
            session.created_at = format!("2026-08-{:02}T00:00:00Z", index + 1);
            session.project_directory = Some(format!("/projects/proj{project:02}").into());
            sessions.insert(session.id.clone(), session);
            index += 1;
        }
    }
    let mut dashboard = DashboardState::new(
        config(),
        State {
            close_kinds: Default::default(),
            last_oracle_choices: Default::default(),
            operator_presence: Default::default(),
            last_subagent_policies: Default::default(),
            subagents: Default::default(),
            environment_owners: Default::default(),
            version: STATE_VERSION,
            sessions,
            mount_history: Default::default(),
            container_sizes: Default::default(),
        },
        BTreeMap::new(),
    );
    crate::test_support::publish_fixture_verdicts(&mut dashboard);
    // One turn of the dial reaches the minimized list.
    minimize_all_panes(&mut dashboard);
    dashboard
}

// Hard-won: #1707: a clipped Sessions row drew pin/menu controls over empty space and accepted clicks.
#[test]
fn sessions_rows_clip_at_the_pane_bottom_without_floating_actions() {
    let mut dashboard = minimized_sessions_dashboard(1, 1);
    let first_session = dashboard.state.sessions.get_mut("session-00").unwrap();
    first_session.title = "First clipped".into();
    first_session.acp_session_title = None;
    dashboard.focus_sessions();
    dashboard.select_active_session("session-00");

    // A compact session takes two lines; its project heading makes the first
    // row three lines tall. The heading and title fit in two rows.
    let mut terminal = Terminal::new(TestBackend::new(50, 5)).unwrap();
    let render = |frame: &mut ratatui::Frame<'_>, dashboard: &DashboardState| {
        let layout = crate::render::SessionsLayout::new(dashboard, frame.area().width - 2);
        crate::render::render_sessions(frame, frame.area(), dashboard, &layout)
    };
    let mut result = None;
    terminal
        .draw(|frame| {
            result = Some(render(frame, &dashboard));
        })
        .unwrap();
    let first = result.expect("Sessions render result");
    assert_eq!(first.session_row_areas.len(), 1);
    assert_eq!(first.session_row_areas[0].1.height, 1);
    assert_eq!(first.project_heading_areas.len(), 1);
    let lines = buffer_lines(terminal.backend().buffer());
    assert!(lines.join("\n").contains("proj00"), "{lines:?}");
    assert!(lines.join("\n").contains("First clipped"), "{lines:?}");
    assert!(!lines.join("\n").contains("No sessions yet"), "{lines:?}");

    dashboard.session_row_areas = first.session_row_areas;
    dashboard.project_heading_areas = first.project_heading_areas;
    dashboard.begin_surface_frame();
    terminal
        .draw(|frame| crate::surface_controls::render_session_row_actions(frame, &dashboard))
        .unwrap();
    dashboard.end_surface_frame();
    let lines = buffer_lines(terminal.backend().buffer());
    assert!(lines.join("\n").contains('◇'), "{lines:?}");
    assert!(lines.join("\n").contains('⋯'), "{lines:?}");
    let first_index = dashboard
        .ordered_sessions()
        .iter()
        .position(|session| session.id == "session-00")
        .unwrap();
    let form = dashboard.surface_form.borrow();
    assert!(
        form.control_area(crate::surface_controls::SurfaceControl::Session(
            first_index
        ))
        .is_some()
    );
    assert!(
        form.control_area(crate::surface_controls::SurfaceControl::SessionPin(
            first_index
        ))
        .is_some()
    );
    drop(form);

    // With only the heading line available, the session title and its controls
    // are clipped away and have no hit area.
    let mut short_dashboard = minimized_sessions_dashboard(1, 1);
    let session = short_dashboard
        .state
        .sessions
        .get_mut("session-00")
        .unwrap();
    session.title = "First clipped".into();
    session.acp_session_title = None;
    short_dashboard.focus_sessions();
    short_dashboard.select_active_session("session-00");
    let mut short_terminal = Terminal::new(TestBackend::new(50, 4)).unwrap();
    let mut short_result = None;
    short_terminal
        .draw(|frame| short_result = Some(render(frame, &short_dashboard)))
        .unwrap();
    let short = short_result.expect("short Sessions render result");
    assert!(short.session_row_areas.is_empty());
    assert_eq!(short.project_heading_areas.len(), 1);
    let lines = buffer_lines(short_terminal.backend().buffer());
    assert!(lines.join("\n").contains("proj00"), "{lines:?}");
    assert!(!lines.join("\n").contains("First clipped"), "{lines:?}");
    short_dashboard.session_row_areas = short.session_row_areas;
    short_dashboard.project_heading_areas = short.project_heading_areas;
    short_dashboard.begin_surface_frame();
    short_terminal
        .draw(|frame| crate::surface_controls::render_session_row_actions(frame, &short_dashboard))
        .unwrap();
    short_dashboard.end_surface_frame();
    let lines = buffer_lines(short_terminal.backend().buffer());
    assert!(!lines.join("\n").contains('◇'), "{lines:?}");
    assert!(!lines.join("\n").contains('⋯'), "{lines:?}");
    assert_eq!(
        short_dashboard.handle_mouse(mouse_at(MouseEventKind::Down(MouseButton::Left), (2, 2),)),
        DashboardAction::None
    );
    assert_eq!(
        short_dashboard.handle_mouse(mouse_at(MouseEventKind::Down(MouseButton::Right), (2, 2),)),
        DashboardAction::None
    );
    assert!(short_dashboard.pane_menu.is_none());

    // A final row whose content exactly fills the viewport is included even
    // though its project separator spills below the viewport.
    let mut spaced_dashboard = minimized_sessions_dashboard(2, 1);
    let first_session = spaced_dashboard
        .state
        .sessions
        .get_mut("session-00")
        .unwrap();
    first_session.title = "First fitting".into();
    first_session.acp_session_title = None;
    let second_session = spaced_dashboard
        .state
        .sessions
        .get_mut("session-01")
        .unwrap();
    second_session.title = "Next project".into();
    second_session.acp_session_title = None;
    spaced_dashboard.focus_sessions();
    spaced_dashboard.select_active_session("session-00");
    let mut terminal = Terminal::new(TestBackend::new(50, 6)).unwrap();
    let mut result = None;
    terminal
        .draw(|frame| {
            result = Some(render(frame, &spaced_dashboard));
        })
        .unwrap();
    let with_spacing = result.expect("Sessions render result");
    let first_index = spaced_dashboard
        .ordered_sessions()
        .iter()
        .position(|session| session.id == "session-00")
        .unwrap();
    assert_eq!(with_spacing.session_row_areas.len(), 1);
    assert_eq!(with_spacing.session_row_areas[0].0, first_index);
    assert_eq!(with_spacing.session_row_areas[0].1.height, 2);
    assert_eq!(with_spacing.project_heading_areas.len(), 1);
    let lines = buffer_lines(terminal.backend().buffer());
    assert!(lines.join("\n").contains("First fitting"), "{lines:?}");
    assert!(!lines.join("\n").contains("Next project"), "{lines:?}");

    spaced_dashboard.session_row_areas = with_spacing.session_row_areas;
    spaced_dashboard.project_heading_areas = with_spacing.project_heading_areas;
    spaced_dashboard.begin_surface_frame();
    terminal
        .draw(|frame| crate::surface_controls::render_session_row_actions(frame, &spaced_dashboard))
        .unwrap();
    spaced_dashboard.end_surface_frame();
    let form = spaced_dashboard.surface_form.borrow();
    assert!(
        form.control_area(crate::surface_controls::SurfaceControl::Session(
            first_index
        ))
        .is_some()
    );
    assert!(
        form.control_area(crate::surface_controls::SurfaceControl::SessionPin(
            first_index
        ))
        .is_some()
    );
}

/// The content rows of the Sessions pane (inside its border) for a
/// minimized list at the given terminal size.
fn minimized_content_rows(dashboard: &mut DashboardState, width: u16, height: u16) -> Vec<String> {
    let lines = drawn(dashboard, width, height);
    let pane = dashboard.pane_areas.unwrap()[0];
    lines[usize::from(pane.y + 1)..usize::from(pane.bottom() - 1)]
        .iter()
        .map(|line| {
            line.chars()
                .skip(usize::from(pane.x) + 1)
                .take(usize::from(pane.width) - 2)
                .collect()
        })
        .collect()
}

/// Minimized Sessions keeps the familiar vertical list but drops every
/// transcript preview beneath the session's summary line.
#[test]
fn a_starting_session_keeps_one_preview_across_incomplete_state_publications() {
    let mut session = running_session();
    session.state = SessionState::Provisioning;
    session.session_title_override = Some("Startup".into());
    let id = session.id.clone();
    let mut dashboard = dashboard_with_session(session);
    dashboard.config.advanced.session_order = mj_core::config::SessionOrder::Priority;
    dashboard.select_active_session(&id);
    dashboard.begin_session_operation(id.clone(), SessionOperationKind::Launching, None);
    let pane = dashboard.browse_pane();
    dashboard.set_pane_session(pane, Some(&id));
    for omit in [false, true] {
        if omit {
            let mut publication = dashboard.state.clone();
            publication.sessions.remove(&id);
            dashboard.set_state(publication);
        }
        let rendered = drawn(&mut dashboard, 140, 40).join("\n");
        assert!(rendered.contains("Startup"), "{rendered}");
        assert_eq!(dashboard.selected_session_id(), Some(id.as_str()));
        assert_eq!(dashboard.pane_session(pane), Some(id.as_str()));
        let rows = drawn_session_rows(&dashboard, 60);
        assert_eq!(rows.len(), 1);
        assert_eq!(
            rows[0].content_height(),
            1,
            "startup remains a single preview line"
        );
    }

    let mut ready = dashboard.state.sessions[&id].clone();
    ready.state = SessionState::Running;
    ready.session_title_override = Some("Ready session".into());
    let mut publication = dashboard.state.clone();
    publication.sessions.insert(id.clone(), ready);
    dashboard.set_state(publication);
    publish_fixture_verdicts(&mut dashboard);
    assert_eq!(drawn_session_rows(&dashboard, 60)[0].content_height(), 1);
    dashboard.finish_session_operation(&id);
    assert!(drawn_session_rows(&dashboard, 60)[0].content_height() > 1);
    let rendered = drawn(&mut dashboard, 140, 40).join("\n");
    assert!(rendered.contains("Ready session"), "{rendered}");
    assert_eq!(dashboard.selected_session_id(), Some(id.as_str()));
}

#[test]
fn idle_parent_shows_working_subagent_with_a_spinner_and_no_idle_clock() {
    let session = running_session();
    let id = session.id.clone();
    let mut dashboard = dashboard_with_session(session.clone());
    serve_attention(
        &mut dashboard,
        &[&id],
        mj_core::attention::SessionAttention::Working,
    );
    let mut verdict = dashboard.verdict(&id);
    verdict.working = true;
    verdict.idle = true;
    verdict.working_descendants = 1;
    dashboard.set_session_verdict(&id, verdict);

    let detail = SessionDetail {
        activity: mj_client::usage_format::SessionActivity {
            state: Some(mj_core::activity::ActivityState::Idle {
                since_ms: Some(1000),
            }),
            ..Default::default()
        },
        ..Default::default()
    };
    dashboard.session_details.insert(id.clone(), detail);

    let rows = drawn_session_rows(&dashboard, 80);
    let lines = &rows[0].lines;
    assert!(
        lines
            .iter()
            .any(|line| line.to_string().contains(theme::glyphs().working))
    );
    let activity = lines
        .iter()
        .find(|line| line.to_string().contains("1 subagent"))
        .unwrap();
    assert_eq!(
        activity.spans[2].content, "1 subagent",
        "the spinner precedes the label"
    );
    assert!(!lines.iter().any(|line| line.to_string().contains("Idle")));
    assert!(dashboard.needs_fast_tick());
    assert!(dashboard.animation_changed());
    assert_eq!(
        session_display_clock(
            &dashboard,
            &session,
            dashboard.session_details.get(&id),
            &[],
            false,
            None,
            60,
        ),
        None
    );
}

#[test]
fn finishing_a_launch_removes_a_preview_absent_from_authoritative_state() {
    let session = running_session();
    let id = session.id.clone();
    let mut dashboard = dashboard_with_session(session);
    dashboard.begin_session_operation(id.clone(), SessionOperationKind::Launching, None);
    let mut publication = dashboard.state.clone();
    publication.sessions.remove(&id);
    dashboard.set_state(publication);
    assert!(dashboard.state.sessions.contains_key(&id));
    dashboard.finish_session_operation(&id);
    assert!(!dashboard.state.sessions.contains_key(&id));
    assert!(dashboard.ordered_sessions().is_empty());
}

/// A session row is coloured by the same state rule the expanded rows
/// use: idle is blue, active work yellow, and a failed session red.
#[test]
fn the_minimized_list_colours_a_session_row_by_state() {
    let colour_of = |mut dashboard: DashboardState| {
        let mut terminal = Terminal::new(TestBackend::new(120, 44)).expect("terminal");
        terminal
            .draw(|frame| render(frame, &mut dashboard))
            .expect("draw the minimized list");
        let buffer = terminal.backend().buffer();
        let lines = buffer_lines(buffer);
        let row = lines
            .iter()
            .position(|line| line.contains("ACP pretty"))
            .expect("a session row");
        buffer[(cell_column(&lines[row], "ACP pretty"), row as u16)].fg
    };

    let mut healthy = minimized_sessions_dashboard(1, 1);
    crate::test_support::serve_attention(
        &mut healthy,
        &["session-00"],
        mj_core::attention::SessionAttention::Idle,
    );

    assert_eq!(colour_of(healthy), theme::palette().session_idle);

    let mut busy = minimized_sessions_dashboard(1, 1);
    busy.session_details
        .get_mut("session-00")
        .expect("the session detail")
        .current_turn_started_at = Some(1);
    crate::test_support::serve_attention(
        &mut busy,
        &["session-00"],
        mj_core::attention::SessionAttention::Working,
    );
    assert_eq!(colour_of(busy), theme::palette().session_activity);

    let mut failed = minimized_sessions_dashboard(1, 1);
    {
        let session = failed
            .state
            .sessions
            .get_mut("session-00")
            .expect("the session");
        session.state = SessionState::Error;
    }
    crate::test_support::serve_attention(
        &mut failed,
        &["session-00"],
        mj_core::attention::SessionAttention::Failed,
    );
    assert_eq!(colour_of(failed), theme::palette().session_error);
}

/// The minimized list is a viewport: selecting a session past the visible
/// rows scrolls the window so it shows, and earlier rows leave view.
#[test]
fn the_minimized_list_scrolls_to_keep_the_selection_visible() {
    let mut dashboard = minimized_sessions_dashboard(12, 1);

    // Selecting the first session keeps the window at the start.
    dashboard.select_active_session("session-00");
    let rows = minimized_content_rows(&mut dashboard, 120, 20);
    assert!(
        rows.iter().any(|line| line.contains("proj00")),
        "first project visible: {rows:?}"
    );
    assert!(
        !rows.iter().any(|line| line.contains("proj11")),
        "last project not yet visible: {rows:?}"
    );

    // Selecting the last session scrolls it into view and the first out.
    dashboard.select_active_session("session-11");
    let rows = minimized_content_rows(&mut dashboard, 120, 20);
    assert!(
        rows.iter().any(|line| line.contains("proj11")),
        "last project scrolled into view: {rows:?}"
    );
    assert!(
        !rows.iter().any(|line| line.contains("proj00")),
        "first project scrolled out: {rows:?}"
    );
}

#[test]
fn the_minimized_list_follows_the_terminal_height_each_frame() {
    let mut dashboard = minimized_sessions_dashboard(3, 2);

    let tall = drawn(&mut dashboard, 120, 44);
    let tall_pane = dashboard.pane_areas.expect("tall panes")[0];
    assert!(
        tall[usize::from(tall_pane.y)].contains('╭')
            && tall[usize::from(tall_pane.y)].contains("Sessi")
    );
    assert_eq!(dashboard.pane_areas.expect("tall panes")[0].height, 40);

    let short = drawn(&mut dashboard, 120, 20);
    let short_pane = dashboard.pane_areas.expect("short panes")[0];
    assert!(
        short[usize::from(short_pane.y)].contains('╭')
            && short[usize::from(short_pane.y)].contains("Sessi")
    );
    assert_eq!(dashboard.pane_areas.expect("short panes")[0].height, 16);

    drawn(&mut dashboard, 120, 44);
    assert_eq!(
        dashboard.pane_areas.expect("tall panes again")[0].height,
        40
    );
}

// Hard-won: 0cb06579: Independent daemon and dashboard quota pollers could disagree; the pane now follows the daemon report and replaces stale snapshots.
#[test]
fn the_profiles_pane_shows_the_daemons_report_and_probing_set_and_nothing_older() {
    let mut dashboard = dashboard_with_session(running_session());
    minimize_all_panes(&mut dashboard);
    let profiles_row = |dashboard: &mut DashboardState| {
        drawn(dashboard, 120, 44)
            .into_iter()
            .find(|line| line.contains("─ Profiles ▾ ──"))
            .expect("the minimized Profiles row")
    };

    dashboard.set_quota_snapshot(mj_client::quota::QuotaSnapshot {
        reports: BTreeMap::from([
            ("claude-1".to_owned(), weekly_quota("claude-1", 63)),
            ("codex-1".to_owned(), weekly_quota("codex-1", 10)),
        ]),
        probing: std::collections::BTreeSet::new(),
        cycles: 1,
        ..Default::default()
    });
    let row = profiles_row(&mut dashboard);
    assert!(row.contains("Anthropic ~63%, OpenAI ~10%*"), "{row:?}");

    // Refreshing preserves the last pool reading and marks the affected pool.
    dashboard.set_quota_snapshot(mj_client::quota::QuotaSnapshot {
        reports: BTreeMap::from([
            ("claude-1".to_owned(), weekly_quota("claude-1", 63)),
            ("codex-1".to_owned(), weekly_quota("codex-1", 10)),
        ]),
        probing: ["codex-1".to_owned()].into(),
        cycles: 1,
        ..Default::default()
    });
    let row = profiles_row(&mut dashboard);
    assert!(row.contains("Anthropic ~63%"), "{row:?}");
    assert!(row.contains("OpenAI ~10%* (refreshing)"), "{row:?}");

    // The snapshot replaces what the dashboard held; it does not add to it.
    dashboard.set_quota_snapshot(mj_client::quota::QuotaSnapshot {
        reports: BTreeMap::from([("codex-1".to_owned(), weekly_quota("codex-1", 12))]),
        ..Default::default()
    });
    let row = profiles_row(&mut dashboard);
    assert!(!row.contains("63%"), "{row:?}");
    assert!(row.contains("OpenAI ~12%*"), "{row:?}");
}

#[test]
fn a_refused_quota_check_reads_the_next_check_time_not_unavailable() {
    // A short hold inside the regular interval: the note lasts until the next
    // check, and the last good reading stays on screen beside it.
    let mut held = weekly_quota("claude-1", 63);
    held.rate_limited_until_epoch_seconds = Some(now_seconds() + 60);
    held.next_check_at_epoch_seconds = Some(now_seconds() + 5 * 60);
    // No good reading behind the hold: the report itself is the rate limit.
    let mut only_limited = weekly_quota("codex-1", 0);
    only_limited.windows.clear();
    only_limited.error = Some("rate limited".into());
    only_limited.rate_limited_until_epoch_seconds = Some(now_seconds() + 5 * 60);

    let mut dashboard = dashboard_with_session(running_session());
    dashboard.config.profiles.remove("codex-2");
    dashboard.set_pane_size(SupportPane::Quota, PaneSize::Maximized);
    dashboard.set_quota_snapshot(mj_client::quota::QuotaSnapshot {
        reports: BTreeMap::from([
            ("claude-1".to_owned(), held),
            ("codex-1".to_owned(), only_limited),
        ]),
        ..Default::default()
    });
    let lines = drawn(&mut dashboard, 200, 44);
    assert!(
        lines
            .iter()
            .any(|line| line.contains(" + quota check refused · next in"))
    );
    assert_eq!(
        lines
            .iter()
            .filter(|line| line.contains("quota check refused"))
            .count(),
        1
    );
    for row in dashboard.quota_rows() {
        dashboard.quota_selection = Some(row);
        dashboard.toggle_quota_pool();
    }
    let lines = drawn(&mut dashboard, 200, 44);
    // Profiles waiting for their next check are named in the title instead of
    // holding the refresh age back.
    assert!(
        lines
            .iter()
            .any(|line| line.contains("(refreshed 2h ago, pending: claude-1, codex-1)")),
        "{lines:#?}"
    );
    let claude = lines
        .iter()
        .position(|line| line.contains("claude-1") && !line.contains("Profiles"))
        .unwrap_or_else(|| panic!("the Claude quota reading: {lines:#?}"));
    assert!(lines[claude].contains("63%"), "{lines:#?}");
    assert!(
        lines[claude + 1].contains("quota check refused · next in"),
        "{lines:#?}"
    );
    assert!(!lines[claude + 1].contains("unavailable"), "{lines:#?}");
    let codex = lines
        .iter()
        .find(|line| line.contains("codex-1:"))
        .unwrap_or_else(|| panic!("the Codex quota status: {lines:#?}"));
    assert!(codex.contains("quota check refused · next in"), "{codex:?}");
    assert!(!codex.contains("unavailable"), "{codex:?}");
    assert!(!codex.contains("63%"), "{codex:?}");

    minimize_all_panes(&mut dashboard);
    let row = drawn(&mut dashboard, 120, 44)
        .into_iter()
        .find(|line| line.contains("─ Profiles ▾ ──"))
        .expect("the minimized Profiles row");
    assert!(row.contains("Anthropic ~63%"), "{row:?}");
    assert!(row.contains("codex-1 check refused"), "{row:?}");
}

/// An exhausted profile reads 0%, the same as the open pane's bar. Showing
/// how much has been *used* would read 100% there, which looks like a
/// profile in the best possible shape rather than one with nothing left.
#[test]
fn an_exhausted_quota_reads_zero_in_the_minimized_row() {
    let mut dashboard = dashboard_with_session(running_session());
    dashboard.apply_quota(weekly_quota("claude-1", 0));
    minimize_all_panes(&mut dashboard);

    let quota = drawn(&mut dashboard, 120, 44)
        .into_iter()
        .find(|line| line.contains("─ Profiles ▾ ──"))
        .expect("the minimized Profiles row");
    assert!(quota.contains("Anthropic ~0%"), "{quota:?}");
    assert!(!quota.contains("Anthropic ~100%"), "{quota:?}");
}

#[test]
fn a_rolling_only_quota_keeps_its_percentage_visible() {
    let mut dashboard = dashboard_with_session(running_session());
    let mut quota = weekly_and_five_hour_quota("claude-1", 100, 40);
    quota.windows.remove(0);
    dashboard.apply_quota(quota);
    minimize_all_panes(&mut dashboard);

    let quota = drawn(&mut dashboard, 120, 44)
        .into_iter()
        .find(|line| line.contains("─ Profiles ▾ ──"))
        .expect("the minimized Profiles row");

    assert!(quota.contains("Anthropic 5H ~40%"), "{quota:?}");
    assert!(!quota.contains("Anthropic unavailable"), "{quota:?}");
}

/// A reading that cannot be trusted has to say so. A number that is
/// actually missing, stale or inapplicable is worse than no number.
#[test]
fn the_minimized_rows_stay_explicit_about_readings_they_do_not_have() {
    let mut dashboard = dashboard_with_session(running_session());
    dashboard.set_deployment_capacity_targets(vec![test_capacity_target()]);
    minimize_all_panes(&mut dashboard);

    // No sample at all.
    let lines = drawn(&mut dashboard, 120, 44);
    let targets = |lines: &[String]| {
        lines
            .iter()
            .find(|line| line.contains("─ Targets ▾ ──"))
            .expect("the minimized Targets row")
            .clone()
    };
    assert!(targets(&lines).contains("local unavailable"));

    // A probe in flight.
    let mut capacities = dashboard
        .capacity_details
        .values()
        .cloned()
        .collect::<Vec<_>>();
    capacities[0].refreshing = true;
    dashboard.set_host_capacities(capacities);
    assert!(targets(&drawn(&mut dashboard, 120, 44)).contains("local refreshing…"));

    // A sample too old to trust.
    dashboard.apply_deployment_capacity(
        "local",
        Ok(Some(host_usage(7))),
        now_seconds() - mj_core::targets::CAPACITY_SAMPLE_STALE_AFTER_SECONDS - 60,
    );
    assert!(
        targets(&drawn(&mut dashboard, 120, 44)).contains("local 7% (stale)"),
        "{:?}",
        targets(&drawn(&mut dashboard, 120, 44))
    );

    // No quota report yet is distinct from a failed probe.
    let pending = drawn(&mut dashboard, 120, 44).join("\n");
    assert!(pending.contains("claude-1 refreshing"), "{pending}");
    let mut failed = weekly_and_five_hour_quota("claude-1", 0, 0);
    failed.windows.clear();
    failed.error = Some("unavailable".into());
    dashboard.apply_quota(failed);
    // A quota that failed to refresh.
    let quota = drawn(&mut dashboard, 120, 44)
        .into_iter()
        .find(|line| line.contains("─ Profiles ▾ ──"))
        .expect("the minimized Profiles row");
    assert!(quota.contains("claude-1 unavailable"), "{quota:?}");
}

/// A failed session used to render identically to a healthy one, so the
/// only thing that told you it had failed was pressing Enter on it. Red
/// is the same signal an unreachable relay carries: this row needs
/// attention rather than reading.
#[test]
fn a_failed_session_draws_a_red_summary_at_both_pane_sizes() {
    for size in [PaneSize::Standard, PaneSize::Minimized] {
        let mut healthy = dashboard_with_session(running_session());
        healthy.set_pane_size(SupportPane::Sessions, size);
        let mut failed = {
            let mut session = running_session();
            session.state = SessionState::Error;
            session.last_error = Some("worker bootstrap failed".into());
            dashboard_with_session(session)
        };
        failed.set_pane_size(SupportPane::Sessions, size);
        crate::test_support::serve_attention(
            &mut failed,
            &["session-1"],
            mj_core::attention::SessionAttention::Failed,
        );

        let row_colour = |dashboard: &mut DashboardState| {
            let mut terminal = Terminal::new(TestBackend::new(120, 44)).expect("terminal");
            terminal
                .draw(|frame| render(frame, dashboard))
                .expect("draw the session list");
            let buffer = terminal.backend().buffer();
            let lines = buffer_lines(buffer);
            let status = if dashboard
                .state
                .sessions
                .values()
                .any(|session| session.state == SessionState::Error)
            {
                "Error"
            } else {
                "Idle"
            };
            let row = lines
                .iter()
                .position(|line| line.contains(status))
                .unwrap_or_else(|| panic!("the session's row ({status}): {lines:?}"));
            let column = cell_column(&lines[row], status);
            buffer[(column, row as u16)].fg
        };

        assert_eq!(row_colour(&mut failed), theme::palette().error, "{size:?}");
        assert_ne!(
            row_colour(&mut healthy),
            theme::palette().error,
            "{size:?}: only a session that needs attention is red"
        );
    }
}

/// A week with headroom left is no comfort while the next five hours are
/// spent, so a profile that has dipped into its week reports both figures.
/// An untouched week says everything there is to say on its own, and a
/// profile with no five-hour window has nothing more to add.
#[test]
fn read_idle_session_distinguishes_status_from_identity_in_expanded_and_collapsed_rows() {
    let mut session = stopped_session();
    session.state = SessionState::Running;
    // The detach cursor sits past the only agent message, so nothing is
    // unread; a truly idle live session is still blue.
    session.viewed_through_event_ordinal = 1;
    for collapsed in [false, true] {
        let mut dashboard = dashboard_with_session(session.clone());
        dashboard.focus = Focus::Quota;
        let mut materialized =
            materialized_session_for("session-1", vec![agent_message(1, "seen response")]);
        materialized.execution = MaterializedExecutionState::Idle;
        dashboard.apply_materialized_session(&materialized);
        if collapsed {
            dashboard.focus_sessions();
            dashboard.handle_key(crate::test_support::key(KeyCode::Char('1')));
            dashboard.focus = Focus::Quota;
        }

        let mut terminal = Terminal::new(TestBackend::new(140, 28)).expect("terminal");
        terminal
            .draw(|frame| render(frame, &mut dashboard))
            .expect("draw dashboard");
        let buffer = terminal.backend().buffer();
        let status_y = (buffer.area.y..buffer.area.bottom())
            .find(|y| {
                let row = (buffer.area.x..buffer.area.right())
                    .map(|x| buffer[(x, *y)].symbol())
                    .collect::<String>();
                row.contains("podman")
            })
            .expect("the session's summary row");
        let status = (buffer.area.x..buffer.area.right())
            .map(|x| buffer[(x, status_y)].symbol())
            .collect::<String>();
        assert!(!status.contains("unread"));
        let pane = dashboard.pane_areas.expect("pane areas")[0];
        let identity_x = cell_column(&status, "podman");
        assert!(
            (pane.x + 1..identity_x)
                .filter(|x| summary_text_cell(&buffer[(*x, status_y)]))
                .all(|x| buffer[(x, status_y)].fg == theme::palette().session_idle),
            "{collapsed}: {status}"
        );
        assert_eq!(buffer[(identity_x, status_y)].fg, theme::palette().muted);
    }
}

/// A session the harness has not named and nobody renamed is listed by the
/// title it was created with ("project via fake"), not its id, which the row
/// would otherwise repeat (launch finding R2-8).
// Hard-won: e7eb288e: An unnamed dashboard-created session fell back to its hexadecimal ID instead of the created project/profile title.
#[test]
fn session_name_prefers_override_then_acp_title_then_created_title() {
    let mut session = stopped_session();
    assert_eq!(session_name(&session), "ACP pretty name");

    session.acp_session_title = None;
    assert_eq!(session_name(&session), session.title);

    session.session_title_override = Some("My name".into());
    assert_eq!(session_name(&session), "My name");

    session.session_title_override = None;
    session.title = " ".into();
    assert_eq!(session_name(&session), "session-1");
}

/// The standard local container targets exist whether or not an engine is
/// installed. The Targets pane reads the same availability answer the
/// pickers use, and marks one whose engine is missing rather than listing it
/// as if it could run.
// Hard-won: 0b408d01: Launch finding J-7 showed the Targets pane omitted whether a listed local container engine was unavailable.
#[test]
fn targets_pane_marks_a_local_container_target_whose_engine_is_missing() {
    let mut dashboard = DashboardState::new(config(), State::default(), BTreeMap::new());
    let mut target = test_capacity_target();
    target.target_ids = vec!["podman".into(), "localhost".into()];
    dashboard.set_deployment_capacity_targets(vec![target]);
    let render_text = |dashboard: &mut DashboardState| {
        let mut terminal = Terminal::new(TestBackend::new(120, 40)).expect("terminal");
        terminal
            .draw(|frame| render(frame, dashboard))
            .expect("draw dashboard");
        terminal
            .backend()
            .buffer()
            .content()
            .iter()
            .map(|cell| cell.symbol())
            .collect::<String>()
    };
    assert!(!render_text(&mut dashboard).contains("podman (unavailable)"));

    crate::test_support::answer_availability(&mut dashboard, |dashboard| {
        crate::test_support::availability_answer(dashboard, &["podman"], &[])
    });

    let rendered = render_text(&mut dashboard);
    assert!(rendered.contains("podman (unavailable)"), "{rendered}");
}

/// A machine whose every listed target is unavailable says so once, after the
/// host name: no target list, no capacity cells, no Disks button, and no
/// clickable region for one.
#[test]
fn targets_row_collapses_when_every_target_is_unavailable() {
    let mut dashboard = DashboardState::new(config(), State::default(), BTreeMap::new());
    let mut target = precision_capacity_target();
    target.target_ids = vec!["podman".into()];
    dashboard.set_deployment_capacity_targets(vec![target]);
    dashboard.apply_deployment_capacity(
        "ssh:precision-3260",
        Ok(Some(host_capacity_usage())),
        now_epoch_seconds(),
    );
    dashboard.set_test_capacity_storage(vec![precision_storage(40 << 30, 40 << 30)]);

    // While the target is available the row has a Disks button.
    let before = drawn_dashboard(&mut dashboard, 120);
    assert!(before.contains("Disks ▾"), "{before}");
    assert!(
        dashboard
            .capacity_disks_areas
            .borrow()
            .iter()
            .any(Option::is_some),
        "a Disks hitbox while a target is available"
    );

    crate::test_support::answer_availability(&mut dashboard, |dashboard| {
        crate::test_support::availability_answer(dashboard, &["podman"], &[])
    });
    let rendered = drawn_dashboard(&mut dashboard, 120);
    let row = rendered
        .lines()
        .find(|line| line.contains("precision-3260"))
        .expect("collapsed row");
    let cells = row
        .split("  ")
        .map(str::trim)
        .filter(|cell| !cell.is_empty());
    assert!(
        cells
            .skip_while(|cell| !cell.contains("precision-3260"))
            .map(|cell| cell.trim_matches('│').trim())
            .filter(|cell| !cell.is_empty())
            .eq(["precision-3260", "unavailable"]),
        "{row:?}"
    );
    assert!(!rendered.contains("Disks"), "{rendered}");
    assert!(!rendered.contains("podman (unavailable)"), "{rendered}");
    assert!(
        dashboard
            .capacity_disks_areas
            .borrow()
            .iter()
            .all(Option::is_none),
        "no Disks hitbox on a collapsed row"
    );
}

/// A default candidate whose engine is missing (the user has no Docker and
/// wrote no `docker` target) is not listed in the host row. A target the
/// user wrote whose engine is missing stays, marked unavailable.
/// The config the dashboard installs comes off the runtime feed, which does
/// not serialize `Config::default_targets`. The origin travels beside the
/// config, so a host without Docker lists no `docker` the user never wrote,
/// while a `[targets.docker]` the user wrote stays, marked unavailable.
// Hard-won: 9a81ac2b: The runtime-fed dashboard could not distinguish a synthesized Docker candidate and showed it as unavailable on hosts without Docker.
#[test]
fn feed_installed_config_hides_missing_default_and_switched_off_docker() {
    let docker_missing_row = |configured_docker_enabled: Option<bool>| {
        let mut daemon_config = Config::default();
        if let Some(enabled) = configured_docker_enabled {
            let mut docker = Config::default().with_local_targets().targets["docker"].clone();
            if let TargetTemplate::LocalDocker { container } = &mut docker {
                container.image = "example.test/own:latest".into();
            }
            daemon_config.targets.insert("docker".into(), docker);
            if !enabled {
                daemon_config.disabled_targets.insert("docker".into());
            }
        }
        let daemon_config = daemon_config.with_local_targets();
        let sent = mj_client::runtime_feed::RuntimeMetadata {
            default_targets: daemon_config.default_targets.clone(),
            config: daemon_config.into(),
            ..Default::default()
        };
        let received: mj_client::runtime_feed::RuntimeMetadata =
            serde_json::from_str(&serde_json::to_string(&sent).unwrap()).unwrap();
        let mut dashboard = DashboardState::new(
            received.installed_config(),
            State::default(),
            BTreeMap::new(),
        );
        let mut target = test_capacity_target();
        target.target_ids = vec!["docker".into(), "localhost".into()];
        dashboard.set_deployment_capacity_targets(vec![target]);
        crate::test_support::answer_availability(&mut dashboard, |dashboard| {
            crate::test_support::availability_answer(dashboard, &["docker"], &[])
        });
        drawn_dashboard(&mut dashboard, 160)
    };

    let default_only = docker_missing_row(None);
    assert!(!default_only.contains("docker"), "{default_only}");
    let user_written = docker_missing_row(Some(true));
    assert!(
        user_written.contains("docker (unavailable)"),
        "{user_written}"
    );
    let switched_off = docker_missing_row(Some(false));
    assert!(!switched_off.contains("docker"), "{switched_off}");
}

/// precision-3260: an unreachable session on a full disk read as plain
/// "Unreachable". Its row now says "Disk full", and the Targets row shows the
/// host as full, both from the daemon's one storage verdict.
// Hard-won: 540c9202: A real full-disk incident made every worker appear merely unreachable and caused recovery to retry writes on the same full filesystem.
#[test]
fn an_unreachable_session_on_a_full_disk_says_disk_full() {
    let session = precision_session();
    let mut dashboard = dashboard_with_session(session.clone());
    dashboard.set_session_connectivity(&session.id, false);
    dashboard.set_deployment_capacity_targets(vec![mj_core::targets::DeploymentCapacityTarget {
        stable_identity: None,
        id: "ssh:precision-3260".into(),
        host: "precision-3260".into(),
        target_ids: vec!["precision".into()],
        kind: mj_core::targets::DeploymentCapacityKind::Host,
        local: false,
        probes: Vec::new(),
        local_storage_paths: Vec::new(),
        storage_warning: None,
        probe_error: None,
    }]);
    let draw = |dashboard: &mut DashboardState| {
        let mut terminal = Terminal::new(TestBackend::new(160, 40)).expect("terminal");
        terminal
            .draw(|frame| render(frame, dashboard))
            .expect("draw dashboard");
        terminal
            .backend()
            .buffer()
            .content()
            .iter()
            .map(|cell| cell.symbol())
            .collect::<String>()
    };
    let rendered = draw(&mut dashboard);
    assert!(rendered.contains("Unreachable"), "{rendered}");
    assert!(!rendered.contains("Disk full"));

    // A full filesystem the session does not write to changes nothing.
    let mut elsewhere = precision_storage(40 << 30, 40 << 30);
    elsewhere.filesystems[1].space.paths = vec!["/srv".into()];
    elsewhere.filesystems[1].condition = mj_core::targets::storage::StorageCondition::Full;
    dashboard.set_test_capacity_storage(vec![elsewhere]);
    assert!(!draw(&mut dashboard).contains("Disk full"));

    // Its managed clone's filesystem is full: the row and the Targets pane
    // say so.
    dashboard.set_test_capacity_storage(vec![precision_storage(40 << 30, 0)]);
    let rendered = draw(&mut dashboard);
    assert!(rendered.contains("Disk full"), "{rendered}");
    assert!(
        rendered.contains("/home/jonathan/Projects full ▾"),
        "the Targets row: {rendered}"
    );
}

/// `symbols = "ascii"` must reach the Targets pane's own row text, such as
/// the Disks cell's dropdown mark. The symbol set is read from the dashboard's
/// own configuration, the way a running session selects it, rather than
/// through the thread-local override the render pipeline itself already
/// scopes to that configuration.
#[test]
fn ascii_symbols_reach_the_capacity_row() {
    let mut ascii_config = config();
    ascii_config.advanced.symbols = Some(mj_core::config::SymbolSet::Ascii);
    let mut dashboard = DashboardState::new(ascii_config, State::default(), BTreeMap::new());
    dashboard.set_deployment_capacity_targets(vec![precision_capacity_target()]);
    dashboard.apply_deployment_capacity(
        "ssh:precision-3260",
        Ok(Some(host_capacity_usage())),
        now_epoch_seconds(),
    );
    dashboard.set_test_capacity_storage(vec![precision_storage(40 << 30, 40 << 30)]);
    let rendered = drawn_dashboard(&mut dashboard, 200);
    let row = rendered
        .lines()
        .find(|line| line.contains("precision-3260"))
        .expect("capacity row");
    assert!(row.is_ascii(), "{row:?}");
    assert!(row.contains("37%"), "{row:?}");
    assert!(row.contains("75%"), "{row:?}");
    assert!(row.contains("Disks v"), "{row:?}");
}

fn precision_capacity_target() -> mj_core::targets::DeploymentCapacityTarget {
    mj_core::targets::DeploymentCapacityTarget {
        stable_identity: None,
        id: "ssh:precision-3260".into(),
        host: "precision-3260".into(),
        target_ids: vec!["precision".into()],
        kind: mj_core::targets::DeploymentCapacityKind::Host,
        local: false,
        probes: Vec::new(),
        local_storage_paths: Vec::new(),
        storage_warning: None,
        probe_error: None,
    }
}

/// The Disks cell names a filesystem only when it is low or full; free space
/// on filesystems that are fine answers no question. Clicking the cell, or
/// `d` on the selected row, opens its details in a dropdown without changing
/// the one-line table layout.
// Hard-won: #1597: config failures must remain visible with no sampled disks.
#[test]
fn capacity_disks_warning_opens_without_filesystems() {
    let mut dashboard = DashboardState::new(config(), State::default(), BTreeMap::new());
    let mut target = precision_capacity_target();
    target.storage_warning = Some("mbx config: broken file".into());
    dashboard.set_deployment_capacity_targets(vec![target]);
    let rendered = drawn_dashboard(&mut dashboard, 160);
    assert!(rendered.contains("Disks ! ▾"), "{rendered}");
    dashboard.begin_capacity_disks_menu(0);
    assert!(dashboard.pane_menu.is_some());
    let rendered = drawn_dashboard(&mut dashboard, 160);
    assert!(rendered.contains("mbx config: broken file"), "{rendered}");
}

#[test]
fn capacity_disks_cell_opens_a_dropdown_and_keeps_the_table_one_line_per_target() {
    let mut dashboard = DashboardState::new(config(), State::default(), BTreeMap::new());
    dashboard.set_deployment_capacity_targets(vec![precision_capacity_target()]);
    dashboard.set_test_capacity_storage(vec![precision_storage(40 << 30, 40 << 30)]);
    let rendered = drawn_dashboard(&mut dashboard, 160);
    assert!(rendered.contains("Disks ▾"), "{rendered}");
    assert!(!rendered.contains("free"), "{rendered}");

    // ~/Projects drops below the low-space line, and `/` is fine.
    dashboard.set_test_capacity_storage(vec![precision_storage(40 << 30, 3 << 30)]);
    let rendered = drawn_dashboard(&mut dashboard, 160);
    let summary = "/home/jonathan/Projects low ▾";
    let (row, line) = rendered
        .lines()
        .enumerate()
        .find(|(_, line)| line.contains(summary))
        .expect("the low filesystem is named");
    let column = line[..line.find(summary).unwrap()].chars().count();
    let point = (u16::try_from(column).unwrap(), u16::try_from(row).unwrap());
    dashboard.handle_mouse(mouse_at(MouseEventKind::Down(MouseButton::Left), point));
    dashboard.handle_mouse(mouse_at(MouseEventKind::Up(MouseButton::Left), point));
    assert_eq!(dashboard.focus, Focus::Targets);
    assert_eq!(capacity_table_lines(&dashboard), 1);
    assert!(dashboard.pane_menu.is_some());

    let rendered = drawn_dashboard(&mut dashboard, 160);
    assert!(
        rendered.contains("/home/jonathan/Projects low ▴"),
        "{rendered}"
    );
    assert!(rendered.contains("/ 40.0G free of 500.0G"), "{rendered}");
    assert!(
        rendered.contains("/home/jonathan/Projects 3.0G free of 1000.0G low"),
        "{rendered}"
    );
    assert_eq!(rendered.matches("precision-3260").count(), 1, "{rendered}");
    let mut terminal = Terminal::new(TestBackend::new(160, 40)).expect("terminal");
    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .expect("draw disk details");
    let buffer = terminal.backend().buffer();
    let lines = buffer_lines(buffer);
    let low_row = lines
        .iter()
        .position(|line| line.contains("3.0G free of 1000.0G low"))
        .expect("low filesystem detail");
    let low_column = lines[low_row]
        .find("3.0G free of 1000.0G low")
        .expect("detail column");
    assert_eq!(
        buffer[(
            u16::try_from(low_column).unwrap(),
            u16::try_from(low_row).unwrap()
        )]
            .fg,
        mj_chat::theme::palette().warning
    );

    // The cell remains a close target even though the dropdown is modal.
    dashboard.handle_mouse(mouse_at(MouseEventKind::Down(MouseButton::Left), point));
    dashboard.handle_mouse(mouse_at(MouseEventKind::Up(MouseButton::Left), point));
    assert!(dashboard.pane_menu.is_none());

    // The command opens the same anchored details list for the selected row.
    dashboard.handle_key(key(KeyCode::Char('d')));
    assert!(dashboard.pane_menu.is_some());
    assert_eq!(capacity_table_lines(&dashboard), 1);
    let rendered = drawn_dashboard(&mut dashboard, 160);
    assert!(
        rendered.contains("/home/jonathan/Projects 3.0G free of 1000.0G low"),
        "{rendered}"
    );
    dashboard.handle_key(key(KeyCode::Char('d')));
    assert!(dashboard.pane_menu.is_none());
}

fn now_epoch_seconds() -> u64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap_or_default()
        .as_secs()
}

fn host_capacity_usage() -> DeploymentCapacityUsage {
    DeploymentCapacityUsage {
        ec2_instance_type: None,
        physical_memory: None,
        memory_pool: false,
        cpu_percent: Some(37),
        memory_used_bytes: 3,
        memory_total_bytes: 4,
        logical_cores: 8,
        disk_total_bytes: None,
        storage: Vec::new(),
    }
}

#[test]
fn capacity_pane_never_presents_missing_readings_as_zero_resource_use() {
    let mut dashboard = DashboardState::new(config(), State::default(), BTreeMap::new());
    dashboard.set_deployment_capacity_targets(vec![test_capacity_target()]);
    dashboard.apply_deployment_capacity(
        "local",
        Ok(Some(DeploymentCapacityUsage {
            ec2_instance_type: None,
            physical_memory: None,
            memory_pool: false,
            cpu_percent: None,
            memory_used_bytes: 0,
            memory_total_bytes: 0,
            logical_cores: 8,
            disk_total_bytes: None,
            storage: Vec::new(),
        })),
        now_epoch_seconds(),
    );

    let rendered = drawn_dashboard(&mut dashboard, 200);
    let row = rendered
        .lines()
        .find(|line| line.contains("podman"))
        .expect("capacity row");
    assert_eq!(row.matches("unavailable").count(), 2, "{row:?}");
    assert!(!row.contains("0%"), "{row:?}");
}

fn drawn_dashboard(dashboard: &mut DashboardState, width: u16) -> String {
    let mut terminal = Terminal::new(TestBackend::new(width, 40)).expect("terminal");
    terminal
        .draw(|frame| render(frame, dashboard))
        .expect("draw dashboard");
    buffer_lines(terminal.backend().buffer()).join("\n")
}

/// A probe that failed and a reading that stopped refreshing both keep the
/// last numbers on screen and say why they cannot be trusted, instead of
/// rendering exactly like a reading taken a moment ago.
#[test]
fn capacity_rows_mark_a_failed_probe_and_a_sample_that_stopped_refreshing() {
    let mut failed = DashboardState::new(config(), State::default(), BTreeMap::new());
    failed.set_deployment_capacity_targets(vec![test_capacity_target()]);
    failed.apply_deployment_capacity(
        "local",
        Ok(Some(host_capacity_usage())),
        now_epoch_seconds(),
    );
    let fresh_width = capacity_table_width(&failed);
    failed.apply_deployment_capacity("local", Err("probe timed out".into()), now_epoch_seconds());
    assert_eq!(
        capacity_table_width(&failed),
        fresh_width,
        "a notice must not widen the Targets table"
    );
    let rendered = drawn_dashboard(&mut failed, 200);
    assert!(rendered.contains("37%"), "{rendered}");
    assert!(rendered.contains("75%"), "{rendered}");
    assert!(rendered.contains("stale: probe timed out"), "{rendered}");

    // The notice takes its own line inside the target's row, starting under
    // the Targets column and running on across the columns after it, so the
    // pane never asks for a wider terminal to show it.
    let lines = rendered.lines().collect::<Vec<_>>();
    let readings = lines
        .iter()
        .position(|line| line.contains("37%"))
        .expect("the row of readings");
    let notice = lines[readings + 1];
    assert!(notice.contains("stale: probe timed out"), "{rendered}");
    assert_eq!(
        notice.find("stale"),
        lines[readings].find("podman"),
        "{rendered}"
    );
    assert_eq!(capacity_table_lines(&failed), 2, "{rendered}");

    let mut aged = DashboardState::new(config(), State::default(), BTreeMap::new());
    aged.set_deployment_capacity_targets(vec![test_capacity_target()]);
    aged.apply_deployment_capacity(
        "local",
        Ok(Some(host_capacity_usage())),
        now_epoch_seconds().saturating_sub(3_600),
    );
    let rendered = drawn_dashboard(&mut aged, 200);
    assert!(rendered.contains("stale: sampled 1h ago"), "{rendered}");

    let mut never_sampled = DashboardState::new(config(), State::default(), BTreeMap::new());
    never_sampled.set_deployment_capacity_targets(vec![test_capacity_target()]);
    never_sampled.apply_deployment_capacity(
        "local",
        Err("probe timed out".into()),
        now_epoch_seconds(),
    );
    let rendered = drawn_dashboard(&mut never_sampled, 200);
    assert!(rendered.contains("unavailable"), "{rendered}");
    assert!(!rendered.contains("stale"), "{rendered}");
}

/// A notice never costs the readings their place. A table row taller than the
/// pane makes the table scroll past the selected row, so in a pane with room
/// for one content line the reading keeps that line and the notice waits for
/// the room it needs.
#[test]
fn a_one_line_targets_viewport_keeps_a_stale_reading_on_screen() {
    let mut dashboard = DashboardState::new(config(), State::default(), BTreeMap::new());
    dashboard.set_deployment_capacity_targets(vec![test_capacity_target()]);
    dashboard.apply_deployment_capacity(
        "local",
        Ok(Some(host_capacity_usage())),
        now_epoch_seconds(),
    );
    dashboard.apply_deployment_capacity(
        "local",
        Err("probe timed out".into()),
        now_epoch_seconds(),
    );

    let drawn = |dashboard: &mut DashboardState, height: u16| {
        let mut terminal = Terminal::new(TestBackend::new(40, height)).expect("terminal");
        terminal
            .draw(|frame| {
                dashboard.begin_surface_frame();
                render_capacity(frame, Rect::new(0, 0, 40, height), dashboard, None);
                dashboard.end_surface_frame();
            })
            .expect("draw the Targets pane");
        buffer_lines(terminal.backend().buffer())
    };

    // Border, heading, and a single content line.
    let lines = drawn(&mut dashboard, 4);
    assert!(
        lines
            .iter()
            .any(|line| line.contains("local") && line.contains("37%")),
        "the selected target keeps its reading: {lines:#?}"
    );
    assert!(
        !lines.iter().any(|line| line.contains("stale")),
        "a notice with no line to itself is not drawn over a reading: {lines:#?}"
    );

    // One more row of room and the notice is back on its own line.
    let lines = drawn(&mut dashboard, 5);
    assert!(lines.iter().any(|line| line.contains("37%")), "{lines:#?}");
    assert!(
        lines
            .iter()
            .any(|line| line.contains("stale: probe timed out")),
        "{lines:#?}"
    );

    // The same holds with a target after the stale one: the selected target
    // keeps its line rather than the pane settling on the next one.
    let mut dashboard = DashboardState::new(config(), State::default(), BTreeMap::new());
    dashboard.set_deployment_capacity_targets(
        ["host-0", "host-1"]
            .into_iter()
            .map(|host| mj_core::targets::DeploymentCapacityTarget {
                stable_identity: None,
                id: host.into(),
                host: host.into(),
                target_ids: vec!["podman".into()],
                kind: mj_core::targets::DeploymentCapacityKind::Host,
                local: false,
                probes: Vec::new(),
                local_storage_paths: Vec::new(),
                storage_warning: None,
                probe_error: None,
            })
            .collect(),
    );
    dashboard.apply_deployment_capacity("host-0", Ok(Some(host_usage(11))), now_epoch_seconds());
    dashboard.apply_deployment_capacity("host-1", Ok(Some(host_usage(12))), now_epoch_seconds());
    dashboard.apply_deployment_capacity(
        "host-1",
        Err("probe timed out".into()),
        now_epoch_seconds(),
    );
    dashboard.capacity_index = 1;
    let lines = drawn(&mut dashboard, 4);
    assert!(
        lines
            .iter()
            .any(|line| line.contains("host-1") && line.contains("12%")),
        "the selected target keeps its reading: {lines:#?}"
    );
    assert!(
        !lines.iter().any(|line| line.contains("host-0")),
        "the pane does not settle on the target before it: {lines:#?}"
    );
}

/// Each notice line belongs to its own row, wherever the table scrolled to:
/// it is drawn from the layout the table settled on, not from the row's index.
#[test]
fn a_scrolled_targets_table_keeps_each_notice_under_its_own_row() {
    let mut dashboard = DashboardState::new(config(), State::default(), BTreeMap::new());
    let targets = (0..4)
        .map(|index| {
            let mut target = test_capacity_target();
            let id = format!("host-{index}");
            target.id.clone_from(&id);
            target.host.clone_from(&id);
            target.target_ids = vec!["podman".into()];
            target
        })
        .collect::<Vec<_>>();
    dashboard.set_deployment_capacity_targets(targets);
    for index in 0..4_u8 {
        dashboard.apply_deployment_capacity(
            &format!("host-{index}"),
            Ok(Some(host_usage(10 + index))),
            now_epoch_seconds(),
        );
    }
    // Two hosts whose probes failed, one above the other, so a notice drawn
    // from the row index instead of the row's height lands on the wrong line.
    for host in ["host-1", "host-2"] {
        dashboard.apply_deployment_capacity(
            host,
            Err("probe timed out".into()),
            now_epoch_seconds(),
        );
    }
    dashboard.capacity_index = 3;

    let mut terminal = Terminal::new(TestBackend::new(60, 8)).expect("terminal");
    terminal
        .draw(|frame| {
            dashboard.begin_surface_frame();
            render_capacity(frame, Rect::new(0, 0, 50, 8), &mut dashboard, None);
            dashboard.end_surface_frame();
        })
        .expect("draw the Targets pane");
    let lines = buffer_lines(terminal.backend().buffer());
    assert!(
        !lines.iter().any(|line| line.contains("host-0")),
        "the table scrolled past its first rows: {lines:#?}"
    );
    for (index, cpu) in [(1_u8, "11%"), (2, "12%")] {
        let readings = lines
            .iter()
            .position(|line| line.contains(&format!("host-{index}")) && line.contains(cpu))
            .unwrap_or_else(|| panic!("host-{index} keeps its own row: {lines:#?}"));
        let notice = &lines[readings + 1];
        assert!(notice.contains("stale: probe timed out"), "{lines:#?}");
        assert_eq!(
            notice.find("stale"),
            lines[readings].find("podman"),
            "the notice starts under the Targets column: {lines:#?}"
        );
    }
    assert_eq!(
        lines
            .iter()
            .filter(|line| line.contains("probe timed out"))
            .count(),
        2,
        "one notice per failed probe, each on its own line: {lines:#?}"
    );
}

// Hard-won: 6dec78fe: An in-flight Resuming row kept showing its source profile and target after the operation had recorded its destination.
#[test]
fn resuming_row_shows_the_destination_profile_and_target_not_the_stale_record() {
    // The controller updates the session's own last_profile/target as
    // soon as a resume starts, but the dashboard's local session
    // snapshot only refreshes once the operation finishes. The in-flight
    // row must show where the resume is going, not where it came from.
    let session = stopped_session();
    assert_eq!(session.last_profile, "codex-1");
    assert_eq!(session.target_template_id, "podman");
    let mut resuming = operation(SessionOperationKind::Resuming, None);
    resuming.resume_destination = Some(("grok-1".into(), "localhost".into()));

    let text = session_metadata_text(&session, None, Some(&resuming), 1_012, &config());

    assert!(text.contains("grok-1"), "{text}");
    assert!(text.contains("localhost"), "{text}");
}

#[test]
fn move_panel_elapsed_counts_the_operation_across_stage_changes() {
    let mut dashboard = dashboard_with_session(running_session());
    let now = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .unwrap()
        .as_secs();
    dashboard.begin_session_operation_at(
        "session-1".into(),
        SessionOperationKind::Moving,
        None,
        now - 125,
    );
    dashboard
        .session_operations
        .get_mut("session-1")
        .unwrap()
        .active_stages
        .insert(ProvisionStage::Restoring, now);
    let mut terminal = Terminal::new(TestBackend::new(160, 40)).unwrap();
    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .unwrap();
    let text = buffer_lines(terminal.backend().buffer()).join("\n");
    assert!(text.contains("Current stage: Restore"), "{text}");
    assert!(text.contains("Elapsed: 2m"), "{text}");
}

// Hard-won: 90c11161: The launch clock paired each new stage name with elapsed time from the whole operation instead of that stage.
#[test]
fn stage_clock_counts_from_when_the_stage_began_not_the_operation() {
    let session = stopped_session();
    let mut operation = operation(
        SessionOperationKind::Launching,
        Some(ProvisionStage::Booting),
    );
    // The operation started at 1_000 but the stage only began at 1_040;
    // the clock must count from the stage, not the whole operation.
    operation
        .active_stages
        .insert(ProvisionStage::Booting, 1_040);

    let text = session_metadata_text(&session, None, Some(&operation), 1_052, &config());
    assert!(text.contains("Boot 12s"), "{text}");
}

#[test]
fn launch_clock_names_concurrent_stages_in_lifecycle_order() {
    let session = stopped_session();
    let mut operation = operation(SessionOperationKind::Launching, None);
    operation
        .active_stages
        .insert(ProvisionStage::Syncing, 1_003);
    operation
        .active_stages
        .insert(ProvisionStage::Cloning, 1_002);

    let text = session_metadata_text(&session, None, Some(&operation), 1_012, &config());
    assert!(text.contains("Clone, Sync 10s"), "{text}");
}

#[test]
fn focused_panes_use_quiet_rounded_borders_and_accent_titles_without_focus_labels() {
    let mut dashboard = dashboard_with_session(running_session());
    dashboard.set_deployment_capacity_targets(vec![test_capacity_target()]);
    let backend = TestBackend::new(120, 40);
    let mut terminal = Terminal::new(backend).expect("terminal");
    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .expect("draw dashboard");
    let rendered = terminal
        .backend()
        .buffer()
        .content()
        .iter()
        .map(|cell| cell.symbol())
        .collect::<String>();
    assert!(rendered.contains("╭ Sessions "));
    assert!(rendered.contains("Targets"));
    assert!(!rendered.contains("[focused]"));

    for (focus, rounded) in [(Focus::Quota, "╭ Profiles"), (Focus::Targets, "╭ Targets")] {
        dashboard.focus = focus;
        terminal
            .draw(|frame| render(frame, &mut dashboard))
            .expect("draw dashboard");
        let rendered = terminal
            .backend()
            .buffer()
            .content()
            .iter()
            .map(|cell| cell.symbol())
            .collect::<String>();
        assert!(rendered.contains(rounded), "{focus:?}: {rendered:?}");
        assert!(!rendered.contains("[focused]"));
        let pane_index = if focus == Focus::Quota { 2 } else { 1 };
        let area = dashboard.pane_areas.expect("pane areas")[pane_index];
        let border = &terminal.backend().buffer()[(area.x, area.y)];
        assert_eq!(Some(border.fg), theme::border(true).fg);
        assert_eq!(border.modifier, theme::border(true).add_modifier);
        assert_eq!(
            terminal.backend().buffer()[(area.x + 2, area.y)].fg,
            theme::palette().accent,
        );
    }
}

/// One session whose title is `title`, measured at `recent` permille.
fn dashboard_with_measured_session(title: &str, recent: u16) -> DashboardState {
    let mut session = running_session();
    session.title = title.into();
    session.acp_session_title = None;
    let id = session.id.clone();
    let mut dashboard = dashboard_with_session(session);
    set_cpu(&mut dashboard, &[(&id, recent, recent)]);
    dashboard
}

fn row_texts(dashboard: &DashboardState, width: u16, minimized: bool) -> Vec<String> {
    let options = if minimized {
        SessionRowsRenderOptions::MINIMIZED
    } else {
        SessionRowsRenderOptions::DASHBOARD
    };
    drawn_session_rows_with_options(dashboard, width, options)
        .iter()
        .flat_map(|row| row.lines.iter().map(ToString::to_string))
        .collect()
}

/// The rows from the session's name line on, past the project heading.
fn name_and_following(dashboard: &DashboardState, width: u16, minimized: bool) -> Vec<String> {
    let lines = row_texts(dashboard, width, minimized);
    let start = lines
        .iter()
        .position(|line| line.starts_with('›'))
        .unwrap_or(0);
    lines[start..].to_vec()
}

#[test]
fn a_narrow_session_row_truncates_the_name_before_dropping_cpu() {
    let title = "Refactor the parser to stream tokens";
    let dashboard = dashboard_with_measured_session(title, 230);
    let narrow = name_and_following(&dashboard, 30, false);
    assert!(narrow[0].ends_with("23%"), "{narrow:#?}");
    assert!(!narrow[0].contains(title), "{narrow:#?}");
    assert!(narrow[0].contains("Refactor"), "{narrow:#?}");
    assert!(narrow[0].contains(theme::glyphs().ellipsis), "{narrow:#?}");
    // Too narrow for even a minimal name beside the figure: the figure goes.
    let tiny = name_and_following(&dashboard, 16, false);
    assert!(tiny.iter().all(|line| !line.contains('%')), "{tiny:#?}");
    assert!(tiny[0].contains("Refac"), "{tiny:#?}");
}

/// An open CPU report over two machines: machine-a lists three sessions and
/// machine-b two. Every measured session's recent share is 23%.
fn two_machine_cpu_report() -> (
    DashboardState,
    mj_core::snapshot_map::SnapshotMap<String, mj_client::runtime_feed::SessionCpuView>,
) {
    use mj_client::runtime_feed::SessionCpuView;
    let mut dashboard = dashboard_with_session(running_session());
    dashboard.state.sessions.clear();
    let mut cpu = mj_core::snapshot_map::SnapshotMap::new();
    for (id, machine, hourly) in [
        ("slow", "machine-a", Some(100)),
        ("fast", "machine-a", Some(300)),
        ("other", "machine-b", Some(200)),
        ("missing", "machine-b", None),
        ("failed", "machine-a", None),
    ] {
        let mut session = running_session();
        session.id = id.into();
        session.title = id.into();
        session.acp_session_title = None;
        session.target_template_id = machine.into();
        dashboard.state.sessions.insert(id.into(), session);
        if let Some(hourly) = hourly {
            cpu.insert(
                id.into(),
                SessionCpuView::Measured {
                    usage: mj_core::cpu_usage::SessionCpuUsage {
                        recent_permille: 230,
                        hourly_permille: hourly,
                        hourly_covered_secs: 840,
                        online_cpus: 8,
                        scope: mj_core::cpu_usage::CpuSampleScope::ProcessTree,
                    },
                },
            );
        }
    }
    cpu.insert(
        "failed".into(),
        SessionCpuView::Unavailable {
            reason: "permission denied".into(),
        },
    );
    dashboard.set_session_cpu(cpu.clone().into_iter().collect());
    dashboard.set_deployment_capacity_targets(
        ["machine-a", "machine-b"]
            .into_iter()
            .map(|host| mj_core::targets::DeploymentCapacityTarget {
                stable_identity: None,
                id: host.into(),
                host: host.into(),
                target_ids: vec![host.into()],
                kind: DeploymentCapacityKind::Host,
                local: true,
                probes: Vec::new(),
                local_storage_paths: Vec::new(),
                storage_warning: None,
                probe_error: None,
            })
            .collect(),
    );
    dashboard.dispatch_command(crate::CommandId::SessionCpuReport);
    (dashboard, cpu)
}

/// The rows a modal titled `title` spans, from its top border to its bottom.
fn modal_rows(lines: &[String], title: &str) -> std::ops::RangeInclusive<usize> {
    let top = lines
        .iter()
        .position(|line| line.contains(title))
        .unwrap_or_else(|| panic!("{title} is drawn:\n{}", lines.join("\n")));
    let column = lines[top]
        .find('╭')
        .expect("the title row is the top border");
    let bottom = (top + 1..lines.len())
        .find(|row| {
            lines[*row]
                .get(column..)
                .is_some_and(|rest| rest.starts_with('╰'))
        })
        .expect("the modal has a bottom border");
    top..=bottom
}

#[test]
fn session_cpu_report_keeps_its_size_across_tabs_and_switches_metric() {
    let (mut dashboard, _) = two_machine_cpu_report();
    let mut terminal = Terminal::new(TestBackend::new(160, 40)).unwrap();
    let mut draw = |dashboard: &mut DashboardState| {
        terminal.draw(|frame| render(frame, dashboard)).unwrap();
        buffer_lines(terminal.backend().buffer())
    };

    let first = draw(&mut dashboard);
    let rows = modal_rows(&first, "CPU by session");
    assert!(first.join("\n").contains("fast  [codex-1]"));
    dashboard.handle_key(key(KeyCode::Right));
    let second = draw(&mut dashboard);
    assert!(second.join("\n").contains("other  [codex-1]"));
    assert_eq!(
        modal_rows(&second, "CPU by session"),
        rows,
        "the shorter machine keeps the dialog's size"
    );

    // The stacked buttons choose the figure the rows, totals and tabs show.
    dashboard.handle_key(key(KeyCode::Left));
    let text = draw(&mut dashboard).join("\n");
    assert!(text.contains("machine-a · 40%+ hourly"), "{text}");
    assert!(text.contains("30% hourly"), "{text}");
    assert!(text.contains("(process tree; 14m)"), "{text}");
    let recent = point(&draw(&mut dashboard), "Recent");
    click_cpu_report(&mut dashboard, recent);
    let text = draw(&mut dashboard).join("\n");
    assert!(text.contains("machine-a · 46%+ recent"), "{text}");
    assert!(text.contains("machine-b · 23%+ recent"), "{text}");
    assert!(text.contains("fast  [codex-1]  23% recent"), "{text}");
    assert!(!text.contains("hourly"), "{text}");
    assert!(
        !text.contains("(process tree; 14m)"),
        "the covered period qualifies only the hourly average:\n{text}"
    );
    let hourly = point(&draw(&mut dashboard), "Hourly");
    click_cpu_report(&mut dashboard, hourly);
    assert!(
        draw(&mut dashboard)
            .join("\n")
            .contains("machine-a · 40%+ hourly")
    );
}

#[test]
fn session_cpu_report_groups_sorts_and_refreshes_while_open() {
    use mj_client::runtime_feed::SessionCpuView;
    let (mut dashboard, mut cpu) = two_machine_cpu_report();
    let mut terminal = Terminal::new(TestBackend::new(160, 40)).unwrap();
    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .unwrap();
    let text = buffer_lines(terminal.backend().buffer()).join("\n");
    assert!(
        text.find("machine-a ·").unwrap() < text.find("machine-b ·").unwrap(),
        "{text}"
    );
    assert!(text.contains("machine-a · 40%+ hourly"), "{text}");
    assert!(text.contains("machine-b · 20%+ hourly"), "{text}");
    assert!(
        text.find("fast  [codex-1]").unwrap() < text.find("slow  [codex-1]").unwrap(),
        "{text}"
    );
    assert!(
        text.find("slow  [codex-1]").unwrap() < text.find("failed  [codex-1]").unwrap(),
        "{text}"
    );
    assert!(text.contains("permission denied"));
    assert!(text.contains("(process tree; 14m)"));
    assert!(
        !text.contains("other  [codex-1]"),
        "the second machine is a tab:\n{text}"
    );

    // Tabs stay alphabetically ordered, and Right displays the next machine.
    dashboard.handle_key(key(KeyCode::Right));
    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .unwrap();
    let text = buffer_lines(terminal.backend().buffer()).join("\n");
    assert!(text.contains("other  [codex-1]"), "{text}");
    assert!(text.contains("no CPU data yet"), "{text}");
    assert!(!text.contains("fast  [codex-1]"), "{text}");

    // A click on a tab selects it without changing the alphabetic tab order.
    let tab = point(
        &text.lines().map(str::to_owned).collect::<Vec<_>>(),
        "machine-a ·",
    );
    click_cpu_report(&mut dashboard, tab);
    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .unwrap();
    let text = buffer_lines(terminal.backend().buffer()).join("\n");
    assert!(text.contains("fast  [codex-1]"), "{text}");
    assert!(
        text.find("machine-a ·").unwrap() < text.find("machine-b ·").unwrap(),
        "{text}"
    );
    dashboard.acknowledge_render();
    cpu.insert(
        "other".into(),
        SessionCpuView::Measured {
            usage: mj_core::cpu_usage::SessionCpuUsage {
                recent_permille: 230,
                hourly_permille: 900,
                hourly_covered_secs: 3600,
                online_cpus: 8,
                scope: mj_core::cpu_usage::CpuSampleScope::ProcessTree,
            },
        },
    );
    dashboard.set_session_cpu(cpu.into_iter().collect());
    assert!(
        dashboard.clock_changed(),
        "an open report must be invalidated by a CPU sample"
    );
    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .unwrap();
    let text = buffer_lines(terminal.backend().buffer()).join("\n");
    assert!(
        text.find("machine-a ·").unwrap() < text.find("machine-b ·").unwrap(),
        "{text}"
    );
}

fn click_cpu_report(dashboard: &mut DashboardState, position: (u16, u16)) -> DashboardAction {
    for kind in [
        MouseEventKind::Down(MouseButton::Left),
        MouseEventKind::Up(MouseButton::Left),
    ] {
        let action = dashboard.handle_mouse(mouse_at(kind, position));
        if kind == MouseEventKind::Up(MouseButton::Left) {
            return action;
        }
    }
    unreachable!()
}

#[test]
fn session_cpu_report_opens_on_the_selected_sessions_machine() {
    let mut dashboard = dashboard_with_session(running_session());
    let mut first = running_session();
    first.id = "machine-a-session".into();
    first.title = first.id.clone();
    first.acp_session_title = None;
    first.target_template_id = "machine-a".into();
    let mut selected = running_session();
    selected.id = "machine-b-session".into();
    selected.title = selected.id.clone();
    selected.acp_session_title = None;
    selected.target_template_id = "machine-b".into();
    let mut state = dashboard.state.clone();
    state.sessions.clear();
    state.sessions.insert(first.id.clone(), first);
    state.sessions.insert(selected.id.clone(), selected.clone());
    dashboard.set_state(state);
    dashboard.set_deployment_capacity_targets(
        ["machine-a", "machine-b"]
            .into_iter()
            .map(|host| mj_core::targets::DeploymentCapacityTarget {
                stable_identity: None,
                id: host.into(),
                host: host.into(),
                target_ids: vec![host.into()],
                kind: DeploymentCapacityKind::Host,
                local: true,
                probes: Vec::new(),
                local_storage_paths: Vec::new(),
                storage_warning: None,
                probe_error: None,
            })
            .collect(),
    );
    dashboard.select_active_session(&selected.id);
    dashboard.dispatch_command(crate::CommandId::SessionCpuReport);

    let text = drawn(&mut dashboard, 120, 32).join("\n");
    assert!(text.contains("machine-b-session  [codex-1]"), "{text}");
    assert!(!text.contains("machine-a-session  [codex-1]"), "{text}");
}

fn measured_cpu(recent: u16, hourly: u16) -> mj_client::runtime_feed::SessionCpuView {
    mj_client::runtime_feed::SessionCpuView::Measured {
        usage: mj_core::cpu_usage::SessionCpuUsage {
            recent_permille: recent,
            hourly_permille: hourly,
            hourly_covered_secs: 3600,
            online_cpus: 8,
            scope: mj_core::cpu_usage::CpuSampleScope::ProcessTree,
        },
    }
}

/// A parent with the given running sub-agents, each named by its id.
fn dashboard_with_subagents(children: &[&str]) -> (DashboardState, String) {
    let (mut dashboard, parent) = crate::test_support::dashboard_with_one_subagent();
    let mut state = dashboard.state.clone();
    let template = state.sessions["child-session"].clone();
    let relation = state.subagents["child-session"].clone();
    state.sessions.remove("child-session");
    state.subagents.remove("child-session");
    for id in children {
        let mut child = template.clone();
        child.id = (*id).into();
        child.title = (*id).into();
        child.acp_session_title = None;
        let mut link = relation.clone();
        link.child_session_id = (*id).into();
        link.request_key = format!("request-{id}");
        state.sessions.insert(child.id.clone(), child);
        state.subagents.insert((*id).into(), link);
    }
    dashboard.set_state(state);
    (dashboard, parent)
}

fn dashboard_with_nested_workspaces() -> (DashboardState, String) {
    use mj_core::subagent::SubagentKind;

    let (mut dashboard, root) = dashboard_with_subagents(&["orchestrator", "worker", "reviewer"]);
    let mut state = dashboard.state.clone();
    for (id, title) in [
        (&*root, "Root"),
        ("orchestrator", "Orchestrator"),
        ("worker", "Worker"),
        ("reviewer", "Reviewer"),
    ] {
        let session = state.sessions.get_mut(id).unwrap();
        session.title = title.into();
        session.acp_session_title = None;
    }
    state
        .subagents
        .get_mut("orchestrator")
        .unwrap()
        .orchestrator = true;
    for id in ["worker", "reviewer"] {
        let relation = state.subagents.get_mut(id).unwrap();
        relation.parent_session_id = "orchestrator".into();
    }
    state.subagents.get_mut("reviewer").unwrap().kind = SubagentKind::Reviewer;
    dashboard.set_state(state);
    serve_attention(
        &mut dashboard,
        &["orchestrator", "worker", "reviewer"],
        mj_core::attention::SessionAttention::Working,
    );
    dashboard.focus_sessions();
    (dashboard, root)
}

#[test]
fn golden_subagent_workspace_depth_two() {
    let (mut dashboard, root) = dashboard_with_nested_workspaces();
    let mut output = String::new();
    append_dashboard_golden(&mut output, "Top-level Sessions", 108, 26, &mut dashboard);
    dashboard.open_subagent_workspace(root);
    dashboard.open_subagent_workspace("orchestrator".into());
    append_dashboard_golden(&mut output, "Depth-two sub-agents", 108, 26, &mut dashboard);
    dashboard.open_reviewer_workspace("orchestrator".into());
    append_dashboard_golden(&mut output, "Depth-two reviewers", 108, 26, &mut dashboard);
    mj_core::golden::assert_golden(
        env!("CARGO_MANIFEST_DIR"),
        "subagent-workspace-depth-two",
        &output,
    );
}

#[test]
fn subagent_workspace_depth_two_navigation_and_narrow_breadcrumb() {
    let (mut dashboard, root) = dashboard_with_nested_workspaces();
    assert_eq!(
        dashboard
            .ordered_sessions()
            .iter()
            .map(|s| s.id.as_str())
            .collect::<Vec<_>>(),
        [root.as_str()]
    );
    assert_eq!(
        dashboard.handle_key(key(KeyCode::Right)),
        DashboardAction::OpenSubagents {
            parent_id: root.clone()
        }
    );
    dashboard.open_subagent_workspace(root.clone());
    assert_eq!(dashboard.selected_session_id(), Some("orchestrator"));
    assert_eq!(
        dashboard.handle_key(key(KeyCode::Right)),
        DashboardAction::OpenSubagents {
            parent_id: "orchestrator".into()
        }
    );
    dashboard.open_subagent_workspace("orchestrator".into());
    assert_eq!(dashboard.selected_session_id(), Some("worker"));

    dashboard.state.sessions.get_mut(&root).unwrap().title = "大きなルートの名前".repeat(4);
    let width = 25;
    let height = crate::workspaces::workspace_pane_height(&dashboard, width);
    assert_eq!(height, 3);
    let mut narrow = Terminal::new(TestBackend::new(width, height)).unwrap();
    narrow
        .draw(|frame| crate::workspaces::render_workspace_tabs(frame, frame.area(), &mut dashboard))
        .unwrap();
    let lines = buffer_lines(narrow.backend().buffer());
    assert!(lines[1].contains("… › Orchestrator"), "{lines:?}");
    assert!(lines[1].ends_with("[X]│"), "{lines:?}");

    drawn(&mut dashboard, 108, 26);
    let close = dashboard.subagent_workspace_close_area.unwrap();
    assert_eq!(
        dashboard.handle_mouse(mouse_at(
            MouseEventKind::Down(MouseButton::Left),
            (close.x + 1, close.y)
        )),
        DashboardAction::ExitSubagentWorkspace
    );
    dashboard.close_subagent_workspace();
    assert_eq!(dashboard.subagent_parent_id(), Some(root.as_str()));
    assert_eq!(dashboard.selected_session_id(), Some("orchestrator"));
    dashboard.focus_sessions();
    assert_eq!(
        dashboard.handle_key(key(KeyCode::Esc)),
        DashboardAction::ExitSubagentWorkspace
    );
    dashboard.close_subagent_workspace();
    assert_eq!(dashboard.subagent_parent_id(), None);
    assert_eq!(dashboard.selected_session_id(), Some(root.as_str()));

    dashboard.open_subagent_workspace(root.clone());
    assert_eq!(
        chord(&mut dashboard, crate::CommandId::OpenSubagents),
        DashboardAction::OpenSubagents {
            parent_id: "orchestrator".into()
        }
    );
    dashboard.open_subagent_workspace("orchestrator".into());
    assert_eq!(
        dashboard.handle_key(key(KeyCode::Esc)),
        DashboardAction::ExitSubagentWorkspace
    );
    dashboard.close_subagent_workspace();
    assert_eq!(dashboard.selected_session_id(), Some("orchestrator"));
    dashboard.open_reviewer_workspace("orchestrator".into());
    assert_eq!(dashboard.selected_session_id(), Some("reviewer"));
    for expected in ["orchestrator", root.as_str()] {
        assert_eq!(
            dashboard.handle_key(key(KeyCode::Char('p'))),
            DashboardAction::ExitSubagentWorkspace
        );
        dashboard.close_subagent_workspace();
        assert_eq!(dashboard.selected_session_id(), Some(expected));
    }
    assert_eq!(dashboard.subagent_parent_id(), None);
}

// Hard-won: 298330b19: suspended reviewer history inflated the parent's reviewer badge.
#[test]
fn reviewer_workspace_filters_child_kinds_and_returns_through_nested_workspaces() {
    use mj_core::subagent::SubagentKind;
    let (mut dashboard, parent) = dashboard_with_subagents(&["worker-a", "reviewer-a"]);
    let mut state = dashboard.state.clone();
    state.subagents.get_mut("reviewer-a").unwrap().kind = SubagentKind::Reviewer;
    dashboard.set_state(state);
    assert_eq!(dashboard.reviewer_counts_for(&parent).open, 1);
    dashboard.open_subagent_workspace(parent.clone());
    dashboard.clear_sessions_filter();
    assert_eq!(
        dashboard
            .ordered_sessions()
            .iter()
            .map(|session| session.id.as_str())
            .collect::<Vec<_>>(),
        ["worker-a"]
    );
    dashboard.open_reviewer_workspace(parent.clone());
    assert_eq!(
        dashboard
            .ordered_sessions()
            .iter()
            .map(|session| session.id.as_str())
            .collect::<Vec<_>>(),
        ["reviewer-a"]
    );
    assert_eq!(dashboard.selected_session_id(), Some("reviewer-a"));
    let text = crate::test_support::drawn(&mut dashboard, 120, 40).join("\n");
    assert!(text.contains("Reviewers"), "{text}");
    assert_eq!(
        dashboard.handle_key(key(KeyCode::Esc)),
        DashboardAction::ExitSubagentWorkspace
    );
    dashboard.close_subagent_workspace();
    assert_eq!(dashboard.selected_session_id(), Some(parent.as_str()));
    assert_eq!(dashboard.subagent_parent_id(), None);

    // A reviewer's own child workspace returns to Reviewers, not Subagents.
    dashboard.open_subagent_workspace("reviewer-a".into());
    dashboard.close_subagent_workspace();
    assert!(dashboard.reviewers_workspace_open());
    assert_eq!(dashboard.subagent_parent_id(), Some(parent.as_str()));
    assert_eq!(dashboard.selected_session_id(), Some("reviewer-a"));

    // The shared workspace must select a known reviewer relationship before
    // the scoped daemon feed has loaded that reviewer's full session record.
    let loaded = dashboard.state.clone();
    let mut compact = loaded.clone();
    compact.sessions.remove("reviewer-a");
    dashboard.set_state(compact.clone());
    assert_eq!(dashboard.reviewer_counts_for(&parent).open, 0);
    dashboard.open_reviewer_workspace(parent.clone());
    assert_eq!(dashboard.current_session_id(), Some("reviewer-a"));
    dashboard.set_state(compact);
    assert_eq!(dashboard.current_session_id(), Some("reviewer-a"));
    dashboard.set_state(loaded);
    assert_eq!(dashboard.selected_session_id(), Some("reviewer-a"));
    assert_eq!(dashboard.reviewer_counts_for(&parent).open, 1);
    dashboard.close_subagent_workspace();
    dashboard.set_opening_session(Some(&parent));
    let text = drawn(&mut dashboard, 120, 40).join("\n");
    assert!(text.contains("Reviewers · 1"), "{text}");

    // Lifecycle updates leave the relationship in place for history. The
    // badge follows the session's open state even when that history is loaded.
    let mut closing = dashboard.state.clone();
    closing.sessions.get_mut("reviewer-a").unwrap().state = SessionState::Closing;
    dashboard.set_state(closing);
    assert_eq!(dashboard.reviewer_counts_for(&parent).open, 1);
    let mut stopped = dashboard.state.clone();
    stopped.sessions.get_mut("reviewer-a").unwrap().state = SessionState::Stopped;
    dashboard.set_state(stopped.clone());
    assert_eq!(dashboard.reviewer_counts_for(&parent).open, 0);
    assert_eq!(dashboard.reviewer_counts_for(&parent).total, 1);
    let text = drawn(&mut dashboard, 120, 40).join("\n");
    assert!(text.contains("Reviewers · 0"), "{text}");
    assert_eq!(
        dashboard.managed_child_ids_of_kind(&parent, SubagentKind::Reviewer),
        ["reviewer-a"]
    );

    // Leaving and reopening the scoped history cannot resurrect the count.
    let mut compact = stopped.clone();
    compact.sessions.remove("reviewer-a");
    dashboard.set_state(compact);
    assert_eq!(dashboard.reviewer_counts_for(&parent).open, 0);
    dashboard.set_state(stopped);
    assert_eq!(dashboard.reviewer_counts_for(&parent).open, 0);
}

fn set_cpu(dashboard: &mut DashboardState, entries: &[(&str, u16, u16)]) {
    let mut cpu = mj_core::snapshot_map::SnapshotMap::new();
    for (id, recent, hourly) in entries {
        cpu.insert((*id).into(), measured_cpu(*recent, *hourly));
    }
    dashboard.set_session_cpu(cpu.into_iter().collect());
}

#[test]
fn session_cpu_report_excludes_parked_stopped_and_failed_subagents() {
    let (mut dashboard, _) = dashboard_with_subagents(&[
        "parked-child",
        "stopped-child",
        "error-child",
        "active-child",
    ]);
    let mut state = dashboard.state.clone();
    state.sessions.get_mut("parked-child").unwrap().state = SessionState::Parked;
    state.sessions.get_mut("stopped-child").unwrap().state = SessionState::Stopped;
    state.sessions.get_mut("error-child").unwrap().state = SessionState::Error;
    dashboard.set_state(state);

    let ids = crate::session_cpu_report::report_groups(
        &dashboard,
        crate::session_cpu_report::CpuMetric::Hourly,
    )
    .into_iter()
    .flat_map(|group| group.session_ids)
    .collect::<Vec<_>>();
    assert!(
        ids.contains(&"session-1".to_owned()),
        "parent is active: {ids:?}"
    );
    assert!(
        ids.contains(&"active-child".to_owned()),
        "active child: {ids:?}"
    );
    assert!(!ids.contains(&"parked-child".to_owned()), "{ids:?}");
    assert!(!ids.contains(&"stopped-child".to_owned()), "{ids:?}");
    assert!(!ids.contains(&"error-child".to_owned()), "{ids:?}");
}

#[test]
fn session_cpu_report_selection_stays_with_its_session_after_cpu_resort() {
    let mut dashboard = dashboard_with_session(running_session());
    let mut state = dashboard.state.clone();
    state.sessions.clear();
    for id in ["fast", "middle", "slow"] {
        let mut session = running_session();
        session.id = id.into();
        session.title = id.into();
        session.acp_session_title = None;
        session.target_template_id = "shared-machine".into();
        state.sessions.insert(id.into(), session);
    }
    dashboard.set_state(state);
    set_cpu(
        &mut dashboard,
        &[("fast", 300, 300), ("middle", 200, 200), ("slow", 100, 100)],
    );
    dashboard.dispatch_command(crate::CommandId::SessionCpuReport);
    dashboard.handle_key(key(KeyCode::End));
    let crate::Mode::SessionCpuReport(dialog) = &dashboard.mode else {
        panic!("CPU report is open");
    };
    assert_eq!(dialog.selected_session_id.borrow().as_deref(), Some("slow"));

    set_cpu(
        &mut dashboard,
        &[("fast", 50, 50), ("middle", 200, 200), ("slow", 500, 500)],
    );
    let _ = drawn(&mut dashboard, 120, 30);
    let crate::Mode::SessionCpuReport(dialog) = &dashboard.mode else {
        panic!("CPU report remains open");
    };
    assert_eq!(
        dialog.selected_session_id.borrow().as_deref(),
        Some("slow"),
        "the cursor follows the selected id through re-sorting"
    );
    assert_eq!(dialog.selected_row.get(), 0);
}

#[test]
fn enter_on_a_cpu_report_top_level_row_opens_its_session() {
    let mut dashboard = dashboard_with_session(running_session());
    let session_id = dashboard.selected_session_id().unwrap().to_owned();
    dashboard.dispatch_command(crate::CommandId::SessionCpuReport);

    assert_eq!(
        dashboard.handle_key(key(KeyCode::Enter)),
        DashboardAction::Open {
            session_id: session_id.clone()
        }
    );
    assert!(matches!(dashboard.mode, crate::Mode::Dashboard));
    assert_eq!(dashboard.selected_session_id(), Some(session_id.as_str()));
}

#[test]
fn enter_on_a_cpu_report_subagent_opens_its_parent_view_and_conversation() {
    let (mut dashboard, parent) = dashboard_with_subagents(&["kid-a"]);
    // A filter that would hide the child is cleared by going to it.
    *dashboard.sessions_filter = Some(crate::SessionsFilter {
        query: mj_chat::text_input::TextInput::from_value("matches nothing"),
        state: None,
        editing: false,
    });
    dashboard.dispatch_command(crate::CommandId::SessionCpuReport);
    dashboard.handle_key(key(KeyCode::Down));

    assert_eq!(
        dashboard.handle_key(key(KeyCode::Enter)),
        DashboardAction::Open {
            session_id: "kid-a".into()
        }
    );
    assert_eq!(dashboard.subagent_parent_id(), Some(parent.as_str()));
    assert_eq!(dashboard.selected_session_id(), Some("kid-a"));
    assert!(dashboard.sessions_filter.is_none());
}

#[test]
fn double_click_on_a_cpu_report_subagent_opens_its_parent_view() {
    let (mut dashboard, parent) = dashboard_with_subagents(&["kid-a"]);
    dashboard.dispatch_command(crate::CommandId::SessionCpuReport);
    let first = drawn(&mut dashboard, 120, 35);
    let child_row = point(&first, "kid-a");
    assert_eq!(
        click_cpu_report(&mut dashboard, child_row),
        DashboardAction::None
    );
    let crate::Mode::SessionCpuReport(dialog) = &dashboard.mode else {
        panic!("first click keeps the CPU report open");
    };
    assert_eq!(
        dialog.selected_session_id.borrow().as_deref(),
        Some("kid-a")
    );
    let _ = drawn(&mut dashboard, 120, 35);

    assert_eq!(
        click_cpu_report(&mut dashboard, child_row),
        DashboardAction::Open {
            session_id: "kid-a".into()
        }
    );
    assert_eq!(dashboard.subagent_parent_id(), Some(parent.as_str()));
    assert_eq!(dashboard.selected_session_id(), Some("kid-a"));
}

#[test]
fn cpu_report_subagent_navigation_restores_the_parent_view_after_workspace_switch() {
    let (mut dashboard, parent) = dashboard_with_subagents(&["kid-a"]);
    let mut state = dashboard.state.clone();
    state.sessions.get_mut(&parent).unwrap().workspace_id = "other".into();
    state.sessions.get_mut("kid-a").unwrap().workspace_id = "other".into();
    dashboard.set_state(state);
    dashboard.workspace_order.push("other".into());
    dashboard
        .workspace_names
        .insert("other".into(), "Other".into());
    dashboard.dispatch_command(crate::CommandId::SessionCpuReport);
    dashboard.handle_key(key(KeyCode::Down));

    assert_eq!(
        dashboard.handle_key(key(KeyCode::Enter)),
        DashboardAction::SelectWorkspace {
            workspace_id: "other".into()
        }
    );
    assert_eq!(
        dashboard
            .pending_navigation
            .as_ref()
            .map(|pending| pending.session_id.as_str()),
        Some("kid-a")
    );
    assert_eq!(
        dashboard.navigation_subagent_parent.as_deref(),
        Some(parent.as_str())
    );

    dashboard.set_active_workspace(Some("other".into()));
    assert_eq!(dashboard.subagent_parent_id(), Some(parent.as_str()));
    assert_eq!(dashboard.selected_session_id(), Some("kid-a"));
    assert_eq!(dashboard.take_session_to_open().as_deref(), Some("kid-a"));
}

#[test]
fn parent_cpu_is_its_own_plus_every_live_subagent() {
    let (mut dashboard, parent) = dashboard_with_subagents(&["kid-a", "kid-b"]);
    set_cpu(
        &mut dashboard,
        &[(&parent, 30, 20), ("kid-a", 400, 300), ("kid-b", 250, 100)],
    );
    let share = dashboard.cpu_share(&parent).unwrap();
    assert_eq!((share.permille, share.partial), (680, false));
    assert_eq!(dashboard.cpu_rollup(&parent).hourly_permille, 420);
    // A child's own figure is its own, not folded into anything.
    let child = dashboard.cpu_share("kid-a").unwrap();
    assert_eq!((child.permille, child.partial), (400, false));
}

#[test]
fn parent_cpu_is_marked_partial_when_a_subagent_is_unmeasured() {
    let (mut dashboard, parent) = dashboard_with_subagents(&["kid-a", "kid-b"]);
    set_cpu(&mut dashboard, &[(&parent, 30, 20), ("kid-a", 400, 300)]);
    let share = dashboard.cpu_share(&parent).unwrap();
    assert_eq!((share.permille, share.partial), (430, true));
    assert_eq!(share.label(), "43%+");
    let rollup = dashboard.cpu_rollup(&parent);
    assert_eq!((rollup.measured, rollup.members), (2, 3));
    // Nothing measured anywhere in the tree shows nothing.
    set_cpu(&mut dashboard, &[]);
    assert_eq!(dashboard.cpu_share(&parent), None);
}

#[test]
fn cpu_rollup_is_derived_only_when_samples_or_the_tree_change() {
    let (mut dashboard, parent) = dashboard_with_subagents(&["kid-a"]);
    set_cpu(&mut dashboard, &[(&parent, 30, 20), ("kid-a", 400, 300)]);
    let mut terminal = Terminal::new(TestBackend::new(120, 30)).unwrap();
    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .unwrap();
    dashboard.clock_changed();
    let settled = dashboard.cpu_rollup_derivations();
    for _ in 0..3 {
        terminal
            .draw(|frame| render(frame, &mut dashboard))
            .unwrap();
        dashboard.clock_changed();
    }
    assert_eq!(dashboard.cpu_rollup_derivations(), settled);
    set_cpu(&mut dashboard, &[(&parent, 30, 20), ("kid-a", 500, 300)]);
    assert_eq!(dashboard.cpu_share(&parent).unwrap().permille, 530);
    assert_eq!(dashboard.cpu_rollup_derivations(), settled + 1);
    let mut state = dashboard.state.clone();
    state.subagents.remove("kid-a");
    dashboard.set_state(state);
    assert_eq!(dashboard.cpu_share(&parent).unwrap().permille, 30);
    assert_eq!(dashboard.cpu_rollup_derivations(), settled + 2);
}

// Hard-won: b7d5c8399: process-tree sampling omitted shared-container work and could double count children.
#[test]
fn session_cpu_report_nests_subagents_under_their_parent_with_the_tree_total() {
    let (mut dashboard, parent) = dashboard_with_subagents(&["kid-a", "kid-b"]);
    set_cpu(&mut dashboard, &[(&parent, 30, 20), ("kid-a", 400, 300)]);
    dashboard.dispatch_command(crate::CommandId::SessionCpuReport);
    let mut terminal = Terminal::new(TestBackend::new(140, 30)).unwrap();
    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .unwrap();
    let text = buffer_lines(terminal.backend().buffer()).join("\n");
    println!("{text}");
    let lines = crate::session_cpu_report::report_lines(
        &dashboard,
        crate::session_cpu_report::CpuMetric::Hourly,
    )
    .into_iter()
    .map(|line| line.to_string())
    .collect::<Vec<_>>();
    let parent_line = lines
        .iter()
        .position(|line| line.contains("tree of 3"))
        .unwrap_or_else(|| panic!("{lines:#?}"));
    assert!(
        lines[parent_line].contains("32% hourly+") || lines[parent_line].contains("32%+ hourly"),
        "{lines:#?}"
    );
    // The legacy process-tree figure remains distinct from the tree total.
    assert!(
        lines[parent_line].contains("process tree 2.0%, 2 of 3 measured"),
        "{lines:#?}"
    );
    let recent = crate::session_cpu_report::report_lines(
        &dashboard,
        crate::session_cpu_report::CpuMetric::Recent,
    )
    .into_iter()
    .map(|line| line.to_string())
    .collect::<Vec<_>>();
    assert!(
        recent[parent_line].contains("43%+ recent (tree of 3; process tree 3.0%, 2 of 3 measured)"),
        "{recent:#?}"
    );
    assert!(
        lines[parent_line + 1].starts_with("    kid-a"),
        "{lines:#?}"
    );
    assert!(
        lines[parent_line + 2].starts_with("    kid-b"),
        "{lines:#?}"
    );
    assert!(lines[parent_line + 2].contains("no CPU data yet"));
    let mut golden = lines.join("\n");
    let mut state = dashboard.state.clone();
    for (id, borrowed) in [(&parent, None), (&"kid-a".to_owned(), Some(parent.clone()))] {
        state.sessions.get_mut(id).unwrap().target =
            Some(Box::new(mj_core::state::TargetLocator::LocalDocker {
                container_id: "shared-container".into(),
                borrowed_from: borrowed,
            }));
    }
    // A separately sampled child, including after moving away from the shared container.
    state.sessions.get_mut("kid-b").unwrap().target =
        Some(Box::new(mj_core::state::TargetLocator::LocalBare {
            worker_root: "/independent".into(),
        }));
    dashboard.set_state(state);
    let mut cpu = dashboard
        .session_cpu
        .iter()
        .map(|(id, view)| (id.clone(), view.clone()))
        .collect::<std::collections::HashMap<_, _>>();
    if let mj_client::runtime_feed::SessionCpuView::Measured { usage } =
        cpu.get_mut(&parent).unwrap()
    {
        usage.scope = mj_core::cpu_usage::CpuSampleScope::Container;
    }
    cpu.remove("kid-a");
    cpu.insert("kid-b".into(), measured_cpu(200, 100));
    dashboard.set_session_cpu(cpu.clone().into_iter().collect());
    let report = |dashboard: &DashboardState| {
        crate::session_cpu_report::report_lines(
            dashboard,
            crate::session_cpu_report::CpuMetric::Hourly,
        )
        .into_iter()
        .map(|line| line.to_string())
        .collect::<Vec<_>>()
        .join("\n")
    };
    golden.push_str(&format!(
        "\n\nShared container and independent child\n{}",
        report(&dashboard)
    ));
    assert_eq!(dashboard.cpu_rollup(&parent).hourly_permille, 120);
    assert!(!dashboard.cpu_rollup(&parent).is_partial());
    assert_eq!(
        dashboard.cpu_share("kid-a").unwrap().label(),
        "included in parent"
    );
    assert_eq!(
        crate::session_cpu_report::cpu_summary(&dashboard, "kid-a").main,
        "included in parent"
    );
    // A still-running old child sample is covered by an upgraded container owner.
    cpu.insert("kid-a".into(), measured_cpu(400, 300));
    dashboard.set_session_cpu(cpu.clone().into_iter().collect());
    assert_eq!(dashboard.cpu_rollup(&parent).hourly_permille, 120);
    if let mj_client::runtime_feed::SessionCpuView::Measured { usage } =
        cpu.get_mut("kid-a").unwrap()
    {
        usage.scope = mj_core::cpu_usage::CpuSampleScope::Container;
    }
    dashboard.set_session_cpu(cpu.clone().into_iter().collect());
    let shared_state = dashboard.state.clone();
    let mut moved = shared_state.clone();
    moved.sessions.get_mut(&parent).unwrap().target =
        Some(Box::new(mj_core::state::TargetLocator::LocalDocker {
            container_id: "destination-container".into(),
            borrowed_from: None,
        }));
    dashboard.set_state(moved);
    golden.push_str(&format!(
        "\n\nOwner moved; source child sampled independently\n{}",
        report(&dashboard)
    ));
    assert_eq!(dashboard.cpu_rollup(&parent).hourly_permille, 420);
    assert!(dashboard.cpu_included_in("kid-a").is_none());
    let mut remote = dashboard.state.clone();
    remote.sessions.get_mut("kid-b").unwrap().target_template_id = "other-machine".into();
    dashboard.set_state(remote);
    dashboard.set_deployment_capacity_targets(vec![mj_core::targets::DeploymentCapacityTarget {
        stable_identity: None,
        id: "other-machine".into(),
        host: "other-machine".into(),
        target_ids: vec!["other-machine".into()],
        kind: mj_core::targets::DeploymentCapacityKind::Host,
        local: false,
        probes: Vec::new(),
        local_storage_paths: Vec::new(),
        storage_warning: None,
        probe_error: None,
    }]);
    golden.push_str(&format!(
        "\n\nIndependent child on another machine\n{}",
        report(&dashboard)
    ));
    let groups = crate::session_cpu_report::report_groups(
        &dashboard,
        crate::session_cpu_report::CpuMetric::Hourly,
    );
    let remote_group = groups
        .iter()
        .find(|group| group.key == "other-machine")
        .unwrap();
    assert_eq!(remote_group.total_permille, 100);
    assert_eq!(remote_group.session_ids, vec!["kid-b"]);
    dashboard.set_deployment_capacity_targets(Vec::new());

    dashboard.set_state(shared_state.clone());
    cpu.remove(&parent);
    dashboard.set_session_cpu(cpu.clone().into_iter().collect());
    golden.push_str(&format!(
        "\n\nBorrower supplies shared container sample\n{}",
        report(&dashboard)
    ));
    assert_eq!(dashboard.cpu_rollup(&parent).hourly_permille, 400);
    let mut stopped = shared_state.clone();
    stopped.sessions.get_mut(&parent).unwrap().state = mj_core::state::SessionState::Parked;
    dashboard.set_state(stopped);
    golden.push_str(&format!(
        "\n\nOwner parked; borrower still sampled\n{}",
        report(&dashboard)
    ));
    dashboard.set_state(shared_state);
    cpu.insert(parent.clone(), measured_cpu(30, 20));
    cpu.remove("kid-a");
    if let mj_client::runtime_feed::SessionCpuView::Measured { usage } =
        cpu.get_mut(&parent).unwrap()
    {
        usage.scope = mj_core::cpu_usage::CpuSampleScope::ProcessTree;
    }
    dashboard.set_session_cpu(cpu.clone().into_iter().collect());
    golden.push_str(&format!(
        "\n\nLegacy owner does not cover borrowed child\n{}",
        report(&dashboard)
    ));
    cpu.clear();
    dashboard.set_session_cpu(cpu.into_iter().collect());
    golden.push_str(&format!(
        "\n\nUnknown measurements\n{}\n",
        report(&dashboard)
    ));
    mj_core::golden::assert_golden(env!("CARGO_MANIFEST_DIR"), "session-cpu-scopes", &golden);
}

// Hard-won: c17d3225: A stale table offset hid fitting session rows after a list shrank.
#[test]
fn sessions_pane_shows_every_row_from_the_top_after_the_list_shrank() {
    let (mut dashboard, _parent) = dashboard_with_subagents(&["worker-a", "worker-b"]);
    // An earlier, longer list had scrolled the pane down.
    dashboard.sessions_scroll.set(3);
    let text = crate::test_support::drawn(&mut dashboard, 120, 50).join("\n");
    assert!(text.contains("ACP pretty name"), "{text}");
    assert_eq!(dashboard.sessions_scroll.get(), 0);
}

/// The Sub-agents view is the Sessions pane listing only a parent's children.
/// A render that kept an offset from a longer list hid the first children
/// although all of them fit.
// Hard-won: c17d3225: A stale parent-list offset hid children and made a running child look parked after switching to Sub-agents.
#[test]
fn subagents_pane_shows_every_child_from_the_top_with_a_stale_offset() {
    let (mut dashboard, parent) = dashboard_with_subagents(&["worker-a", "worker-b", "worker-c"]);
    dashboard.open_subagent_workspace(parent);
    dashboard.clear_sessions_filter();
    dashboard.select_active_session("worker-c");
    dashboard.sessions_scroll.set(2);
    let text = crate::test_support::drawn(&mut dashboard, 120, 60).join("\n");
    for id in ["worker-a", "worker-b", "worker-c"] {
        assert!(text.contains(id), "{id} hidden:\n{text}");
    }
    assert_eq!(dashboard.sessions_scroll.get(), 0);
}

/// The screen row of the line that draws `title` in the Sessions pane.
fn row_of_title(lines: &[String], title: &str) -> Option<usize> {
    lines.iter().position(|line| line.contains(title))
}

#[test]
fn sessions_pane_keeps_the_keyboard_selection_centred_and_pins_the_ends() {
    let names = (0..30).map(|n| format!("child-{n:02}")).collect::<Vec<_>>();
    let refs = names.iter().map(String::as_str).collect::<Vec<_>>();
    let (mut dashboard, parent) = dashboard_with_subagents(&refs);
    dashboard.open_subagent_workspace(parent);
    dashboard.clear_sessions_filter();
    dashboard.select_active_session("child-00");
    dashboard.focus = Focus::Sessions;
    let lines = crate::test_support::drawn(&mut dashboard, 120, 40);
    let first = row_of_title(&lines, "child-00").expect("first child drawn at the top");
    assert_eq!(dashboard.sessions_scroll.get(), 0);

    // Walk down one key at a time. Once the selection passes the middle it
    // holds one screen row until the list pins to its end.
    let mut rows = Vec::new();
    let mut offsets = Vec::new();
    for _ in 0..29 {
        dashboard.move_selection(1);
        let lines = crate::test_support::drawn(&mut dashboard, 120, 40);
        offsets.push(dashboard.sessions_scroll.get());
        let selected = dashboard.selected_session_id().expect("selection");
        let title = dashboard.state.sessions[selected].title.clone();
        rows.push(row_of_title(&lines, &title).expect("selected child stays visible"));
    }
    assert!(
        offsets.windows(2).all(|pair| pair[0] <= pair[1]),
        "{offsets:?}"
    );
    let middle = *rows
        .iter()
        .max_by_key(|candidate| rows.iter().filter(|row| row == candidate).count())
        .expect("rows");
    let held = rows.iter().filter(|row| **row == middle).count();
    assert!(held >= 10, "selection holds the centre row: {rows:?}");
    assert!(middle > first + 3, "{rows:?}");
    // At the end the last child is the last row, so the selection has moved
    // below the centre.
    assert!(*rows.last().unwrap() > middle, "{rows:?}");
    // Moving back up to the first child returns the list to its top.
    for _ in 0..29 {
        dashboard.move_selection(-1);
        let _ = crate::test_support::drawn(&mut dashboard, 120, 40);
    }
    assert_eq!(dashboard.sessions_scroll.get(), 0);
}

// The wheel scrolls the Sessions list and leaves the selection where it was,
// even when that scrolls the selected row out of view.
#[test]
fn sessions_wheel_scrolls_past_the_selection_until_it_changes() {
    let names = (0..30).map(|n| format!("child-{n:02}")).collect::<Vec<_>>();
    let refs = names.iter().map(String::as_str).collect::<Vec<_>>();
    let (mut dashboard, parent) = dashboard_with_subagents(&refs);
    dashboard.open_subagent_workspace(parent);
    dashboard.clear_sessions_filter();
    dashboard.select_active_session("child-00");
    dashboard.focus = Focus::Sessions;
    let _ = crate::test_support::drawn(&mut dashboard, 120, 40);

    for _ in 0..8 {
        dashboard.scroll_sessions_view(1);
    }
    let lines = crate::test_support::drawn(&mut dashboard, 120, 40);
    assert_eq!(dashboard.selected_session_id(), Some("child-00"));
    assert!(row_of_title(&lines, "child-00").is_none(), "{lines:#?}");
    let scrolled = dashboard.sessions_scroll.get();
    assert!(scrolled > 0);

    // Later frames keep the wheel's offset.
    let _ = crate::test_support::drawn(&mut dashboard, 120, 40);
    assert_eq!(dashboard.sessions_scroll.get(), scrolled);

    // Choosing the row that is already selected, as Home does, brings it back.
    dashboard.set_selection_for(Focus::Sessions, 0);
    let lines = crate::test_support::drawn(&mut dashboard, 120, 40);
    assert!(row_of_title(&lines, "child-00").is_some(), "{lines:#?}");

    // Moving the selection brings it back into view.
    for _ in 0..8 {
        dashboard.scroll_sessions_view(1);
    }
    let _ = crate::test_support::drawn(&mut dashboard, 120, 40);
    dashboard.move_selection(1);
    let lines = crate::test_support::drawn(&mut dashboard, 120, 40);
    assert_eq!(dashboard.selected_session_id(), Some("child-01"));
    assert!(row_of_title(&lines, "child-01").is_some(), "{lines:#?}");
}

// Hard-won: review of the wheel change: the table scrolled a partly visible
// selected row into view, so click areas pointed at other sessions.
#[test]
fn sessions_wheel_scroll_keeps_click_areas_on_the_rows_drawn() {
    let names = (0..30).map(|n| format!("child-{n:02}")).collect::<Vec<_>>();
    let refs = names.iter().map(String::as_str).collect::<Vec<_>>();
    let (mut dashboard, parent) = dashboard_with_subagents(&refs);
    dashboard.open_subagent_workspace(parent);
    dashboard.clear_sessions_filter();
    dashboard.select_active_session("child-29");
    dashboard.focus = Focus::Sessions;
    // Heights that leave the selected row cut off at the bottom for some offsets.
    for height in [33, 34, 35, 36, 37] {
        dashboard.sessions_wheel_scrolled_from.take();
        dashboard.select_active_session("child-29");
        let _ = crate::test_support::drawn(&mut dashboard, 120, height);
        for _ in 0..28 {
            dashboard.scroll_sessions_view(-1);
            let lines = crate::test_support::drawn(&mut dashboard, 120, height);
            for (index, area) in dashboard.session_row_areas.iter() {
                let title = dashboard.ordered_sessions()[*index].title.clone();
                assert!(
                    lines[usize::from(area.y)].contains(&title),
                    "height {height}: area for {title} shows {:?}",
                    lines[usize::from(area.y)]
                );
            }
        }
    }
}

// A row taller than the short viewport is drawn and its hit area is clipped with it.
#[test]
fn sessions_wheel_draws_clipped_rows_with_visible_hit_areas() {
    let (mut dashboard, parent) = dashboard_with_subagents(&["worker-a", "worker-b"]);
    dashboard.open_subagent_workspace(parent);
    dashboard.clear_sessions_filter();
    dashboard.select_active_session("worker-a");
    dashboard.focus = Focus::Sessions;
    // The pane has room for two lines, shorter than an expanded child row.
    let mut terminal = Terminal::new(TestBackend::new(60, 5)).unwrap();
    for _ in 0..10 {
        dashboard.scroll_sessions_view(1);
        let mut rendered = None;
        terminal
            .draw(|frame| {
                let layout = crate::render::SessionsLayout::new(&dashboard, frame.area().width - 2);
                rendered = Some(crate::render::render_sessions(
                    frame,
                    frame.area(),
                    &dashboard,
                    &layout,
                ));
            })
            .unwrap();
        let visible = rendered.unwrap().session_row_areas;
        assert!(!visible.is_empty());
        let lines = buffer_lines(terminal.backend().buffer());
        for (index, area) in visible {
            assert!(area.height > 0);
            let title = &dashboard.ordered_sessions()[index].title;
            assert!(lines[usize::from(area.y)].contains(title), "{lines:?}");
        }
    }
    let rows = terminal.backend().to_string();
    assert!(!rows.contains("No sessions"), "{rows}");

    // Explicit selection of the last child keeps visible text and matching hit areas.
    dashboard.select_active_session("worker-b");
    for delta in [-1, 1, 1, -1] {
        dashboard.scroll_sessions_view(delta);
        let mut rendered = None;
        terminal
            .draw(|frame| {
                let layout = crate::render::SessionsLayout::new(&dashboard, frame.area().width - 2);
                rendered = Some(crate::render::render_sessions(
                    frame,
                    frame.area(),
                    &dashboard,
                    &layout,
                ));
            })
            .unwrap();
        let visible = rendered.unwrap().session_row_areas;
        assert!(!visible.is_empty());
        let lines = buffer_lines(terminal.backend().buffer());
        for (index, area) in visible {
            assert!(area.height > 0);
            let title = &dashboard.ordered_sessions()[index].title;
            assert!(lines[usize::from(area.y)].contains(title), "{lines:?}");
        }
        let rows = terminal.backend().to_string();
        assert!(!rows.contains("No sessions"), "{rows}");
    }
}

#[test]
fn golden_dashboard_session_render() {
    let mut output = String::new();

    let mut dashboard = dashboard_with_session(running_session());
    apply_materialized_transcript(&mut dashboard, numbered_conversation(2));
    clear_session_activity(&mut dashboard, "session-1");
    dashboard.set_session_attention_for("session-1", mj_core::attention::SessionAttention::Unread);
    dashboard
        .session_details
        .get_mut("session-1")
        .unwrap()
        .queued_prompts
        .push(mj_core::relay::QueuedPrompt {
            id: "queued-1".into(),
            kind: mj_core::state::QueuedCommandKind::Prompt,
            text: "later".into(),
            attachments: Vec::new(),
            created_at_ms: 1,
        });
    append_dashboard_golden(
        &mut output,
        "grouped session summary",
        120,
        30,
        &mut dashboard,
    );

    for (symbols, state_name) in [
        (mj_core::config::SymbolSet::Unicode, "Unicode"),
        (mj_core::config::SymbolSet::Ascii, "ASCII"),
    ] {
        let close = if symbols == mj_core::config::SymbolSet::Unicode {
            '×'
        } else {
            'x'
        };
        let dot = if symbols == mj_core::config::SymbolSet::Unicode {
            '·'
        } else {
            '-'
        };
        let mut dashboard = dashboard_with_session(running_session());
        let mut config = dashboard.config.clone();
        config.advanced.symbols = Some(symbols);
        dashboard.set_config(config);
        clear_session_activity(&mut dashboard, "session-1");
        dashboard.focus_sessions();
        append_dashboard_golden(
            &mut output,
            &format!("{state_name} unfiltered Sessions title"),
            120,
            40,
            &mut dashboard,
        );
        dashboard.handle_key(key(KeyCode::Char('w')));
        append_dashboard_golden(
            &mut output,
            &format!("{state_name} working filter"),
            120,
            40,
            &mut dashboard,
        );
        dashboard.handle_key(key(KeyCode::Char('b')));
        append_dashboard_golden(
            &mut output,
            &format!("{state_name} blocked filter at wide size"),
            240,
            40,
            &mut dashboard,
        );
        dashboard.handle_key(key(KeyCode::Esc));
        append_dashboard_golden(
            &mut output,
            &format!("{state_name} cleared filter"),
            120,
            40,
            &mut dashboard,
        );
        append_golden_value(
            &mut output,
            &format!("{state_name} title markers"),
            (close, dot),
        );
    }

    for (width, side, label) in [
        (80, mj_core::config::SessionsSide::Left, "80 left"),
        (80, mj_core::config::SessionsSide::Right, "80 right"),
        (120, mj_core::config::SessionsSide::Left, "120 left"),
        (120, mj_core::config::SessionsSide::Right, "120 right"),
        (180, mj_core::config::SessionsSide::Left, "180 left"),
        (180, mj_core::config::SessionsSide::Right, "180 right"),
    ] {
        let mut dashboard = dashboard_with_session(running_session());
        dashboard.config.sessions_side = side;
        dashboard
            .session_details
            .get_mut("session-1")
            .expect("fixture detail")
            .queued_prompts
            .push(mj_core::relay::QueuedPrompt {
                id: "queued".into(),
                kind: mj_core::state::QueuedCommandKind::Prompt,
                text: "follow-up".into(),
                attachments: Vec::new(),
                created_at_ms: 1,
            });
        append_dashboard_golden(
            &mut output,
            &format!("expanded rows, {label}"),
            width,
            40,
            &mut dashboard,
        );
    }
    let mut dashboard = dashboard_with_session(running_session());
    dashboard.set_pane_size(SupportPane::Sessions, PaneSize::Minimized);
    append_dashboard_golden(
        &mut output,
        "minimized rows at 80 columns",
        80,
        40,
        &mut dashboard,
    );

    let mut dashboard = dashboard_with_session(running_session());
    dashboard.focus_sessions();
    append_dashboard_golden(&mut output, "expanded session row", 120, 44, &mut dashboard);
    *dashboard.sessions_filter = Some(crate::SessionsFilter {
        query: mj_chat::text_input::TextInput::from_value("quokka"),
        state: None,
        editing: true,
    });
    dashboard.next_sessions_text_search();
    let episode = dashboard.wiki_sync_episode(false).unwrap();
    dashboard.apply_wiki_sync(
        false,
        episode,
        Ok(mj_client::daemon::WikiSyncStatus {
            target: Some(1),
            requested: 1,
            started: 1,
            running: Some(mj_client::daemon::WikiSyncProgress {
                phase: "Native".into(),
                tool: "Codex".into(),
                adapter: 2,
                adapters: 3,
                done: 50,
                total: Some(100),
            }),
            ..Default::default()
        }),
    );
    append_dashboard_golden(
        &mut output,
        "Sessions filter sync progress",
        120,
        44,
        &mut dashboard,
    );
    let mut queued = dashboard
        .sessions_text
        .sync
        .as_ref()
        .unwrap()
        .status
        .clone()
        .unwrap()
        .unwrap();
    queued.target = Some(2);
    queued.requested = 2;
    queued.started = 1;
    // Hard-won: 18753da4d: earlier-pass counts were displayed for a queued successor.
    dashboard.apply_wiki_sync(false, episode, Ok(queued.clone()));
    append_dashboard_golden(
        &mut output,
        "Queued Sessions filter sync",
        120,
        44,
        &mut dashboard,
    );
    dashboard.set_pane_size(SupportPane::Sessions, PaneSize::Minimized);
    append_dashboard_golden(
        &mut output,
        "Minimized queued Sessions filter sync",
        120,
        44,
        &mut dashboard,
    );
    queued.started = 2;
    dashboard.apply_wiki_sync(false, episode, Ok(queued));
    // Hard-won: 538a5336e: minimized Sessions clipped the bar, counts and error cause.
    append_dashboard_golden(
        &mut output,
        "Minimized Sessions filter sync progress",
        120,
        44,
        &mut dashboard,
    );
    dashboard.apply_wiki_sync(false, episode, Err("database is locked".into()));
    append_dashboard_golden(
        &mut output,
        "Minimized Sessions filter sync failure",
        120,
        44,
        &mut dashboard,
    );

    dashboard.apply_wiki_sync(
        false,
        episode,
        Ok(mj_client::daemon::WikiSyncStatus {
            epoch: "fixture".into(),
            target: Some(2),
            requested: 2,
            started: 2,
            finished: 2,
            successful: 2,
            ..Default::default()
        }),
    );
    let (refresh, _) = dashboard.refresh_sessions_text_search().unwrap();
    append_dashboard_golden(
        &mut output,
        "Minimized Sessions filter final read",
        120,
        44,
        &mut dashboard,
    );
    dashboard.apply_sessions_text(refresh, Err("final index read failed".into()));
    append_dashboard_golden(
        &mut output,
        "Minimized Sessions filter final read failure",
        120,
        44,
        &mut dashboard,
    );

    let mut dashboard = minimized_sessions_dashboard(3, 2);
    append_dashboard_golden(
        &mut output,
        "minimized session summaries",
        120,
        44,
        &mut dashboard,
    );

    let mut dashboard = dashboard_with_session(running_session());
    dashboard.set_deployment_capacity_targets(vec![test_capacity_target()]);
    dashboard.apply_deployment_capacity("local", Ok(Some(host_usage(42))), now_seconds());
    dashboard.apply_quota(weekly_quota("claude-1", 63));
    minimize_all_panes(&mut dashboard);
    append_dashboard_golden(
        &mut output,
        "minimized CPU and weekly quota",
        120,
        44,
        &mut dashboard,
    );

    let mut dashboard = dashboard_with_session(running_session());
    dashboard.apply_quota(weekly_and_five_hour_quota("claude-1", 96, 40));
    dashboard.apply_quota(weekly_and_five_hour_quota("codex-1", 100, 40));
    dashboard.apply_quota(weekly_quota("codex-2", 63));
    minimize_all_panes(&mut dashboard);
    append_dashboard_golden(
        &mut output,
        "paired weekly and five-hour quota",
        160,
        44,
        &mut dashboard,
    );

    let mut mirror = stopped_session();
    mirror.state = SessionState::Error;
    mirror.acp_session_title = Some("M".into());
    mirror.checkpoint = None;
    mirror.target = None;
    mirror.last_error = Some("checkpoint failed".into());
    mirror.last_checkpoint_error = Some("sync failed".into());
    mirror.published_mirror_at_ms = Some((now_seconds() as i64 - 9_000) * 1_000);
    let wire_record = serde_json::to_value(&mirror).unwrap();
    let mut dashboard = dashboard_with_session(mirror);
    let mut state = dashboard.state.clone();
    state.sessions.insert(
        "session-1".into(),
        serde_json::from_value(wire_record).unwrap(),
    );
    dashboard.set_state(state);
    append_dashboard_golden(&mut output, "mirror recovery age", 120, 30, &mut dashboard);
    dashboard.handle_key(key(KeyCode::Enter));
    append_dashboard_golden(
        &mut output,
        "mirror recovery dialog",
        120,
        30,
        &mut dashboard,
    );

    mj_core::golden::assert_golden(
        env!("CARGO_MANIFEST_DIR"),
        "dashboard-session-render",
        &output,
    );
}

#[test]
fn golden_dashboard_layout_render() {
    let mut output = String::new();
    let mut notifications = crate::notifications_pane::tests::published_dashboard();
    append_dashboard_golden(
        &mut output,
        "older important card with full-width actions above the conversation",
        80,
        44,
        &mut notifications,
    );
    notifications.notification_skip();
    for character in "I'll investigate.".chars() {
        notifications.handle_key(key(KeyCode::Char(character)));
    }
    append_dashboard_golden(
        &mut output,
        "multi-entry question notification card",
        120,
        44,
        &mut notifications,
    );
    let mut terminal = Terminal::new(TestBackend::new(120, 44)).unwrap();
    terminal
        .draw(|frame| crate::render::render(frame, &mut notifications))
        .unwrap();
    let buffer = terminal.backend().buffer();
    let (x, y) = (0..buffer.area.height)
        .find_map(|y| {
            let row: String = (0..buffer.area.width)
                .map(|x| buffer[(x, y)].symbol())
                .collect();
            row.find("? Newest question ·")
                .map(|byte| (row[..byte].chars().count() as u16, y))
        })
        .expect("notification header");
    append_golden_value(&mut output, "notification header color", buffer[(x, y)].fg);

    let mut dashboard = dashboard_with_session(running_session());
    dashboard.set_workspace_name("UNDERLYING DASHBOARD SENTINEL".into());
    dashboard.focus_sessions();
    open_palette(&mut dashboard);
    for character in "rename".chars() {
        dashboard.handle_key(key(KeyCode::Char(character)));
    }
    let action = dashboard.handle_key(key(KeyCode::Enter));
    append_golden_value(&mut output, "open Rename action", action);
    append_dashboard_golden(
        &mut output,
        "Rename modal over dashboard",
        120,
        30,
        &mut dashboard,
    );

    for height in [32, 44] {
        let mut dashboard = minimized_sessions_dashboard(3, 2);
        dashboard
            .restore_pane_sizes(crate::PaneSizes::default())
            .unwrap();
        dashboard.focus_sessions();
        append_dashboard_golden(
            &mut output,
            &format!("standard panes at height {height}"),
            120,
            height,
            &mut dashboard,
        );
        append_golden_value(
            &mut output,
            &format!("standard transcript area at height {height}"),
            dashboard.focused_transcript_area().unwrap(),
        );
        let action = chord(&mut dashboard, crate::CommandId::TogglePanePreset);
        append_golden_value(&mut output, "compact pane preset action", action);
        append_dashboard_golden(
            &mut output,
            &format!("compact panes at height {height}"),
            120,
            height,
            &mut dashboard,
        );
        append_golden_value(
            &mut output,
            &format!("compact transcript area at height {height}"),
            dashboard.focused_transcript_area().unwrap(),
        );
        let action = chord(&mut dashboard, crate::CommandId::TogglePanePreset);
        append_golden_value(&mut output, "restore pane preset action", action);
        append_dashboard_golden(
            &mut output,
            &format!("restored panes at height {height}"),
            120,
            height,
            &mut dashboard,
        );
        append_golden_value(
            &mut output,
            &format!("restored transcript area at height {height}"),
            dashboard.focused_transcript_area().unwrap(),
        );
    }

    let mut dashboard = dashboard_with_session(running_session());
    dashboard.set_deployment_capacity_targets(vec![test_capacity_target()]);
    for width in [59, 70, 80] {
        append_dashboard_golden(
            &mut output,
            &format!("dashboard at {width} columns"),
            width,
            30,
            &mut dashboard,
        );
        append_golden_value(
            &mut output,
            &format!("dashboard geometry at {width} columns"),
            (
                dashboard.pane_areas,
                dashboard.conversation_area,
                dashboard.sessions_minimized(),
            ),
        );
    }

    // The Workspaces pane names the daemon in use on its bottom border: the
    // other build here, then a daemon too old to say which build it is, then
    // none answering.
    let revision = "6a2a0713".repeat(5);
    for (label, build) in [
        (
            "a Go daemon",
            Some(format!("3.1.0+{revision}.c100.m5000.go")),
        ),
        ("a daemon that names no build", Some("2.21.0".to_owned())),
        ("no daemon answering", None),
    ] {
        append_golden_value(
            &mut output,
            &format!("daemon stamp changes for {label}"),
            dashboard.set_daemon_build(build.as_deref()),
        );
        append_dashboard_golden(
            &mut output,
            &format!("dashboard at 80 columns using {label}"),
            80,
            30,
            &mut dashboard,
        );
    }

    mj_core::golden::assert_golden(
        env!("CARGO_MANIFEST_DIR"),
        "dashboard-layout-render",
        &output,
    );
}

#[test]
fn golden_dashboard_footer_render() {
    let mut output = String::new();

    let mut dashboard = DashboardState::new(config(), State::default(), BTreeMap::new());
    dashboard.set_workspace_name("personal".into());
    dashboard.set_notice("Transient dashboard message");
    append_dashboard_golden(
        &mut output,
        "notice takes over the one-row footer",
        120,
        24,
        &mut dashboard,
    );
    dashboard.notices.clear();
    append_dashboard_golden(
        &mut output,
        "footer hints after notice",
        120,
        24,
        &mut dashboard,
    );

    for focus in [Focus::Sessions, Focus::Targets, Focus::Quota, Focus::Prompt] {
        let mut dashboard = dashboard_with_session(running_session());
        dashboard.set_deployment_capacity_targets(vec![test_capacity_target()]);
        dashboard.focus = focus;
        append_dashboard_golden(
            &mut output,
            &format!("footer at {focus:?} focus"),
            200,
            24,
            &mut dashboard,
        );
    }

    let mut dashboard = dashboard_with_session(running_session());
    dashboard.set_deployment_capacity_targets(vec![test_capacity_target()]);
    dashboard.focus_sessions();
    for width in 0_u16..=80 {
        append_dashboard_golden(
            &mut output,
            &format!("footer at {width} columns"),
            width,
            30,
            &mut dashboard,
        );
    }

    for focus in [Focus::Sessions, Focus::Prompt] {
        let mut dashboard = dashboard_with_session(running_session());
        dashboard.focus = focus;
        let action = dashboard.route_bound_key(&crate::test_support::prefix_key());
        append_golden_value(&mut output, &format!("{focus:?} prefix action"), action);
        append_dashboard_golden(
            &mut output,
            &format!("{focus:?} pending chord"),
            120,
            40,
            &mut dashboard,
        );
        dashboard.cancel_prefix();
        append_dashboard_golden(
            &mut output,
            &format!("{focus:?} after cancelling chord"),
            120,
            40,
            &mut dashboard,
        );
    }

    mj_core::golden::assert_golden(
        env!("CARGO_MANIFEST_DIR"),
        "dashboard-footer-render",
        &output,
    );
}

// Hard-won: 3747d578c: Windows omits the default localhost permission metadata.
#[test]
fn golden_dashboard_resource_panels() {
    let mut output = String::new();

    let mut target_config = Config::default();
    // Pin the permission metadata even on hosts that cannot run local workers.
    target_config
        .targets
        .insert("localhost".into(), TargetTemplate::LocalBare);
    let mut sandbox = Config::default().with_local_targets().targets["docker"].clone();
    let container = match &mut sandbox {
        TargetTemplate::LocalDocker { container } => {
            container.image = "example.test/own:latest".into();
            container.clone()
        }
        _ => unreachable!("docker is a local Docker target"),
    };
    // macOS omits podman from the default targets, but the capacity target
    // below still lists it; pin it so its permission badge renders everywhere.
    target_config
        .targets
        .insert("podman".into(), TargetTemplate::LocalPodman { container });
    target_config.targets.insert("sandbox".into(), sandbox);
    let mut dashboard = DashboardState::new(
        target_config.with_local_targets(),
        State::default(),
        BTreeMap::new(),
    );
    let mut target = test_capacity_target();
    target.target_ids = vec![
        "docker".into(),
        "localhost".into(),
        "podman".into(),
        "sandbox".into(),
    ];
    dashboard.set_deployment_capacity_targets(vec![target]);
    crate::test_support::answer_availability(&mut dashboard, |dashboard| {
        crate::test_support::availability_answer(dashboard, &["docker", "sandbox"], &[])
    });
    append_dashboard_golden(
        &mut output,
        "Targets hides unavailable defaults",
        160,
        40,
        &mut dashboard,
    );

    let mut dashboard = DashboardState::new(config(), State::default(), BTreeMap::new());
    let mut target = test_capacity_target();
    target.target_ids = vec!["podman".into(), "mac-container".into()];
    dashboard.set_deployment_capacity_targets(vec![target]);
    dashboard.apply_deployment_capacity(
        "local",
        Ok(Some(DeploymentCapacityUsage {
            ec2_instance_type: None,
            physical_memory: None,
            memory_pool: false,
            cpu_percent: Some(37),
            memory_used_bytes: 3,
            memory_total_bytes: 4,
            logical_cores: 8,
            disk_total_bytes: None,
            storage: Vec::new(),
        })),
        now_epoch_seconds(),
    );
    dashboard.set_container_capacities(BTreeMap::from([(
        "local".into(),
        mj_client::runtime_feed::RuntimeContainerCapacity {
            target_ids: vec!["podman".into(), "mac-container".into()],
            capacity: mj_core::state::HostContainerCapacity {
                total: mj_core::state::HostContainerSize {
                    cpus: 8,
                    memory_bytes: 4,
                },
                reserved: mj_core::state::HostContainerSize {
                    cpus: 0,
                    memory_bytes: 2 << 30,
                },
                committed: mj_core::state::HostContainerSize {
                    cpus: 0,
                    memory_bytes: 0,
                },
                remaining: mj_core::state::HostContainerSize {
                    cpus: 8,
                    memory_bytes: 0,
                },
                complete: true,
            },
        },
    )]));
    append_dashboard_golden(
        &mut output,
        "grouped host load without sample clock",
        120,
        40,
        &mut dashboard,
    );

    // Why a reading cannot be trusted takes its own line under the Targets
    // column and runs on across the columns after it, cut with an ellipsis
    // rather than widening the table.
    dashboard.apply_deployment_capacity(
        "local",
        Err("probe timed out after twenty seconds".into()),
        now_epoch_seconds(),
    );
    let sent = mj_client::runtime_feed::RuntimeMetadata {
        host_capacities: dashboard
            .capacity_details
            .values()
            .cloned()
            .collect::<Vec<_>>()
            .into(),
        ..Default::default()
    };
    let received: mj_client::runtime_feed::RuntimeMetadata =
        serde_json::from_slice(&serde_json::to_vec(&sent).unwrap()).unwrap();
    dashboard.set_host_capacities(Vec::new());
    dashboard.set_host_capacities(received.host_capacities.into_inner());
    append_dashboard_golden(
        &mut output,
        "stale reading notice under the Targets column",
        100,
        40,
        &mut dashboard,
    );

    let mut dashboard = DashboardState::new(
        config(),
        State::default(),
        BTreeMap::from([(
            "codex-1".into(),
            ProfileQuota {
                account_identity_hash: None,

                paid_credits: None,
                monthly_price_usd: None,
                banked_resets: None,
                profile_id: "codex-1".into(),
                harness: HarnessKind::Codex,
                windows: vec![],
                extra: None,
                error: Some("offline".into()),
                refreshed_at_epoch_seconds: 0,
                rate_limited_until_epoch_seconds: None,
                next_check_at_epoch_seconds: None,
            },
        )]),
    );
    append_dashboard_golden(
        &mut output,
        "quota error with refresh age",
        120,
        28,
        &mut dashboard,
    );

    let mut dashboard = DashboardState::new(
        config(),
        State::default(),
        BTreeMap::from([(
            "claude-1".into(),
            ProfileQuota {
                account_identity_hash: None,

                paid_credits: None,
                monthly_price_usd: None,
                banked_resets: None,
                profile_id: "claude-1".into(),
                harness: HarnessKind::Claude,
                windows: vec![],
                extra: None,
                error: Some("login expired".into()),
                refreshed_at_epoch_seconds: 0,
                rate_limited_until_epoch_seconds: None,
                next_check_at_epoch_seconds: None,
            },
        )]),
    );
    append_dashboard_golden(&mut output, "expired login quota", 120, 28, &mut dashboard);

    let mut api_config = config();
    let mut bedrock = api_config.profiles.remove("claude-1").unwrap();
    bedrock.home = std::path::PathBuf::from("/profiles/bedrock-claude");
    bedrock
        .environment
        .insert("CLAUDE_CODE_USE_BEDROCK".into(), "1".into());
    api_config.profiles.insert("bedrock-claude".into(), bedrock);
    let mut dashboard = DashboardState::new(api_config, State::default(), BTreeMap::new());
    dashboard.apply_quota(ProfileQuota {
        harness: HarnessKind::Claude,
        refreshed_at_epoch_seconds: 0,
        ..api_quota("bedrock-claude")
    });
    let mut quota = api_quota("codex-1");
    quota.refreshed_at_epoch_seconds = 0;
    dashboard.apply_quota(quota);
    append_dashboard_golden(
        &mut output,
        "usage-priced API quota",
        120,
        28,
        &mut dashboard,
    );

    let mut opencode_config = config();
    let mut opencode = opencode_config.profiles["codex-1"].clone();
    opencode.kind = HarnessKind::OpenCode;
    opencode.home = std::path::PathBuf::from("/profiles/opencode");
    opencode_config
        .profiles
        .insert("opencode-1".into(), opencode);
    let mut dashboard = DashboardState::new(opencode_config, State::default(), BTreeMap::new());
    dashboard.apply_quota(ProfileQuota {
        harness: HarnessKind::OpenCode,
        extra: Some(NOT_REPORTED_LABEL.into()),
        refreshed_at_epoch_seconds: 0,
        ..api_quota("opencode-1")
    });
    append_dashboard_golden(
        &mut output,
        "quota a harness never shares",
        120,
        28,
        &mut dashboard,
    );

    let now = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap()
        .as_secs();
    let now = i64::try_from(now).unwrap();
    let mut claude_config = config();
    claude_config.profiles.insert(
        "claude-2".into(),
        claude_config.profiles["claude-1"].clone(),
    );
    let claude_quota = |profile_id: &str, fable: Option<u8>| ProfileQuota {
        account_identity_hash: None,

        paid_credits: None,
        monthly_price_usd: None,
        banked_resets: None,
        profile_id: profile_id.into(),
        harness: HarnessKind::Claude,
        // Fable deliberately precedes the master weekly window: ordering
        // must not change which value fills the weekly bar.
        windows: fable
            .map(|remaining| {
                vec![QuotaWindow {
                    label: "Week (Fable)".into(),
                    remaining_percent: Some(remaining),
                    duration_seconds: Some(604_800),
                    model_scope: Some("fable".into()),
                    used: None,
                    limit: None,
                    resets: None,
                    resets_at_epoch_seconds: None,
                }]
            })
            .unwrap_or_default()
            .into_iter()
            .chain([
                QuotaWindow {
                    label: "Week".into(),
                    remaining_percent: Some(21),
                    duration_seconds: Some(604_800),
                    model_scope: None,
                    used: None,
                    limit: None,
                    resets: None,
                    resets_at_epoch_seconds: Some(now + 2 * 24 * 60 * 60 + 30),
                },
                QuotaWindow {
                    label: "5h".into(),
                    remaining_percent: Some(40),
                    duration_seconds: Some(18_000),
                    model_scope: None,
                    used: None,
                    limit: None,
                    resets: None,
                    resets_at_epoch_seconds: Some(now + 60 * 60 + 30),
                },
            ])
            .collect(),
        extra: None,
        error: None,
        refreshed_at_epoch_seconds: 0,
        rate_limited_until_epoch_seconds: None,
        next_check_at_epoch_seconds: None,
    };
    let mut claude_reports = BTreeMap::from([
        ("claude-1".into(), claude_quota("claude-1", Some(17))),
        ("claude-2".into(), claude_quota("claude-2", None)),
    ]);
    claude_reports.insert(
        "codex-1".into(),
        ProfileQuota {
            harness: HarnessKind::Codex,
            windows: vec![QuotaWindow {
                label: "Week (Fable)".into(),
                remaining_percent: Some(17),
                duration_seconds: Some(604_800),
                model_scope: Some("fable".into()),
                used: None,
                limit: None,
                resets: None,
                resets_at_epoch_seconds: None,
            }],
            ..claude_quota("codex-1", Some(17))
        },
    );
    let mut dashboard = DashboardState::new(claude_config, State::default(), claude_reports);
    append_dashboard_golden(
        &mut output,
        "Claude Fable weekly quota",
        140,
        28,
        &mut dashboard,
    );

    let quota = ProfileQuota {
        account_identity_hash: None,

        paid_credits: None,
        monthly_price_usd: None,
        banked_resets: None,
        profile_id: "codex-1".into(),
        harness: HarnessKind::Codex,
        windows: vec![
            QuotaWindow {
                label: "Week".into(),
                remaining_percent: Some(73),
                duration_seconds: None,
                model_scope: None,
                used: None,
                limit: None,
                resets: Some("09:00 Aug 20".into()),
                resets_at_epoch_seconds: Some(now + 2 * 24 * 60 * 60 + 30),
            },
            QuotaWindow {
                label: "5H".into(),
                remaining_percent: Some(70),
                duration_seconds: None,
                model_scope: None,
                used: None,
                limit: None,
                resets: Some("14:00 Aug 13".into()),
                resets_at_epoch_seconds: Some(now + 60 * 60 + 5 * 60 + 30),
            },
        ],
        extra: None,
        error: None,
        refreshed_at_epoch_seconds: 0,
        rate_limited_until_epoch_seconds: None,
        next_check_at_epoch_seconds: None,
    };
    let mut dashboard = DashboardState::new(
        config(),
        State::default(),
        BTreeMap::from([("codex-1".into(), quota)]),
    );
    append_dashboard_golden(
        &mut output,
        "weekly and five-hour quota columns",
        140,
        28,
        &mut dashboard,
    );

    let quota = ProfileQuota {
        account_identity_hash: None,

        paid_credits: None,
        monthly_price_usd: None,
        banked_resets: Some(1),
        profile_id: "codex-1".into(),
        harness: HarnessKind::Codex,
        windows: vec![
            QuotaWindow {
                label: "Week".into(),
                remaining_percent: Some(73),
                duration_seconds: None,
                model_scope: None,
                used: None,
                limit: None,
                resets: None,
                resets_at_epoch_seconds: Some(now + 2 * 24 * 60 * 60 + 30),
            },
            QuotaWindow {
                label: "5H".into(),
                remaining_percent: Some(70),
                duration_seconds: None,
                model_scope: None,
                used: None,
                limit: None,
                resets: None,
                resets_at_epoch_seconds: Some(now + 60 * 60 + 5 * 60 + 30),
            },
        ],
        extra: None,
        error: None,
        refreshed_at_epoch_seconds: 0,
        rate_limited_until_epoch_seconds: None,
        next_check_at_epoch_seconds: None,
    };
    let mut dashboard = DashboardState::new(
        config(),
        State::default(),
        BTreeMap::from([("codex-1".into(), quota)]),
    );
    append_dashboard_golden(
        &mut output,
        "weekly and five-hour quota at 80 columns",
        80,
        28,
        &mut dashboard,
    );

    let mut agy_config = config();
    agy_config.profiles.insert(
        "agy".into(),
        mj_core::config::HarnessProfile::new(HarnessKind::Antigravity, "/profiles/agy"),
    );
    let mut agy_quota = weekly_and_five_hour_quota("agy", 73, 48);
    agy_quota.harness = HarnessKind::Antigravity;
    for window in &mut agy_quota.windows {
        window.model_scope = Some(
            mj_client::quota::AntigravityQuotaPool::Gemini
                .model_scope()
                .into(),
        );
    }
    let mut claude_pool = weekly_and_five_hour_quota("agy", 0, 81);
    for window in &mut claude_pool.windows {
        window.model_scope = Some(
            mj_client::quota::AntigravityQuotaPool::Claude
                .model_scope()
                .into(),
        );
    }
    agy_quota.windows.extend(claude_pool.windows);
    let mut dashboard = DashboardState::new(
        agy_config,
        State::default(),
        BTreeMap::from([("agy".into(), agy_quota)]),
    );
    dashboard.focus = Focus::Quota;
    dashboard.set_selection_for(Focus::Quota, 1);
    append_dashboard_golden(
        &mut output,
        "Antigravity Gemini and Claude quota pools",
        140,
        28,
        &mut dashboard,
    );
    dashboard.begin_profile_rename();
    assert!(
        matches!(&dashboard.mode, Mode::ConfigId(editor) if editor.old_id == "agy"),
        "the Claude quota row still selects the agy profile"
    );

    mj_core::golden::assert_golden(
        env!("CARGO_MANIFEST_DIR"),
        "dashboard-resource-panels",
        &output,
    );
}

/// Long disk lists stay in the anchored dropdown and can be navigated without
/// increasing the Targets table's row height. A notice line above the Disks
/// cell belongs to its own row and must not shift the cell's hit region.
// Hard-won: 371d4652: Disks hit regions drifted from the text when table columns shrank.
#[test]
fn a_long_disks_dropdown_keeps_the_target_row_one_line_and_scrolls() {
    use mj_core::targets::storage::{FilesystemSpace, TargetStorageView};
    let mut dashboard = DashboardState::new(config(), State::default(), BTreeMap::new());
    // The stale target sorts first, so its notice line sits between the
    // heading and the row whose Disks cell the clicks below land on.
    dashboard.set_deployment_capacity_targets(vec![
        mj_core::targets::DeploymentCapacityTarget {
            stable_identity: None,
            id: "a:stale".into(),
            host: "stale-host".into(),
            target_ids: vec!["podman".into()],
            kind: mj_core::targets::DeploymentCapacityKind::Host,
            local: false,
            probes: Vec::new(),
            local_storage_paths: Vec::new(),
            storage_warning: None,
            probe_error: None,
        },
        precision_capacity_target(),
    ]);
    dashboard.apply_deployment_capacity("a:stale", Ok(Some(host_usage(20))), now_epoch_seconds());
    dashboard.apply_deployment_capacity(
        "a:stale",
        Err("probe timed out".into()),
        now_epoch_seconds(),
    );
    let filesystems = (0..30)
        .map(|index| FilesystemSpace {
            mount: format!("/srv/volume-{index:02}"),
            available_bytes: 40 << 30,
            total_bytes: 100 << 30,
            reserved_bytes: 0,
            paths: vec![format!("/srv/volume-{index:02}")],
            quota_limited: false,
        })
        .collect::<Vec<_>>();
    dashboard.set_test_capacity_storage(vec![TargetStorageView::evaluate(
        "precision-3260",
        Some("/home/jonathan".into()),
        &filesystems,
        Some(1),
        |_| None,
        None,
    )]);
    let table_width = capacity_table_width(&dashboard);
    for width in [table_width - 5, table_width, table_width + 20] {
        for character in 0.."Disks ▾".chars().count() {
            let mut terminal = Terminal::new(TestBackend::new(width + 6, 10)).unwrap();
            terminal
                .draw(|frame| {
                    dashboard.begin_surface_frame();
                    render_capacity(frame, Rect::new(3, 2, width, 6), &mut dashboard, None);
                    dashboard.end_surface_frame();
                })
                .unwrap();
            let lines = buffer_lines(terminal.backend().buffer());
            let (column, row) = point(&lines, "Disks ▾");
            let position = (column + character as u16, row);
            dashboard
                .handle_surface_mouse(mouse_at(MouseEventKind::Down(MouseButton::Left), position));
            dashboard
                .handle_surface_mouse(mouse_at(MouseEventKind::Up(MouseButton::Left), position));
            assert!(
                dashboard.capacity_disks_menu_open("ssh:precision-3260"),
                "Disks character {character} at pane width {width}: {:?}, position {position:?}, regions {:?}",
                lines[usize::from(row)],
                dashboard.capacity_disks_areas.borrow()
            );
            dashboard.handle_key(key(KeyCode::Esc));
        }
    }
    let rendered = drawn_dashboard(&mut dashboard, 160);
    let lines = rendered.lines().map(str::to_owned).collect::<Vec<_>>();
    let disk_cell = point(&lines, "Disks ▾");
    dashboard.handle_mouse(mouse_at(MouseEventKind::Down(MouseButton::Left), disk_cell));
    dashboard.handle_mouse(mouse_at(MouseEventKind::Up(MouseButton::Left), disk_cell));
    assert!(dashboard.pane_menu.is_some());
    // The stale target's reading and notice, plus the row under the dropdown.
    assert_eq!(capacity_table_lines(&dashboard), 3);

    let rendered = drawn_dashboard(&mut dashboard, 160);
    assert!(rendered.contains("precision-3260"), "{rendered}");
    assert!(rendered.contains("Disks ▴"), "{rendered}");
    assert!(rendered.contains("/srv/volume-00 40.0G free"), "{rendered}");
    assert!(!rendered.contains("/srv/volume-29"), "{rendered}");

    for _ in 0..29 {
        dashboard.handle_key(key(KeyCode::Down));
    }
    let rendered = drawn_dashboard(&mut dashboard, 160);
    assert!(rendered.contains("/srv/volume-29 40.0G free"), "{rendered}");
    assert_eq!(capacity_table_lines(&dashboard), 3);
}

// Hard-won: b54b2449a8: AFK omitted classifier intervention after failed turns.
#[test]
fn golden_operator_away_dialog() {
    use crate::ingest::PreparedMaterializedSessionDetail;
    use mj_core::activity::verdict::CompletionEvidence;
    use mj_core::assessment::{Action, Status, TurnAssessment};
    use mj_core::state::{MaterializedSession, MaterializedTurnOutcome, TurnOutcomeKind};

    let mut output = String::new();
    for (symbols, label, width, height) in [
        (mj_core::config::SymbolSet::Unicode, "AFK", 100, 32),
        (mj_core::config::SymbolSet::Ascii, "AFK ASCII", 100, 32),
        (mj_core::config::SymbolSet::Unicode, "AFK small", 32, 12),
        (
            mj_core::config::SymbolSet::Unicode,
            "AFK tall narrow",
            56,
            32,
        ),
        (mj_core::config::SymbolSet::Unicode, "AFK tiny", 10, 5),
    ] {
        let mut config = config();
        config.advanced.symbols = Some(symbols);
        let mut dashboard = DashboardState::new(config, State::default(), BTreeMap::new());
        let mut classified = Vec::new();
        for (index, title) in [
            "Explicit question",
            "Classifier question",
            "Classifier failure",
            "Ordinary idle",
        ]
        .into_iter()
        .enumerate()
        {
            let mut session = running_session();
            session.id = format!("waiting-{index}");
            session.title = title.into();
            session.acp_session_title = None;
            session.viewed_through_event_ordinal = 3;
            if index == 1 {
                session.workspace_id = "other".into();
            }
            let mut materialized = MaterializedSession::empty(&session.id);
            materialized.applied_event_ordinal = 4;
            materialized.transcript = vec![agent_message(2, "I need your decision.")];
            materialized.last_turn_outcome = Some(MaterializedTurnOutcome {
                command_id: format!("prompt-{index}"),
                accepted_ordinal: Some(1),
                turn_start_position: Some(2),
                completed_ordinal: 3,
                completed_at_ms: 1_000,
                outcome: match index {
                    2 => TurnOutcomeKind::Completed {
                        stop_reason: "provider_error".into(),
                    },
                    _ => TurnOutcomeKind::Completed {
                        stop_reason: "EndTurn".into(),
                    },
                },
                work_facts: None,
                answered_through: None,
                diagnostic: None,
                usage: None,
            });
            let assessment = if index == 0 {
                materialized.pending_elicitations = vec![question(&session.id)];
                None
            } else if index == 3 {
                None
            } else {
                let mut assessment = TurnAssessment::pending(
                    format!("prompt-{index}"),
                    3,
                    1_000,
                    CompletionEvidence {
                        stop_reason: if index == 2 {
                            "provider_error"
                        } else {
                            "EndTurn"
                        }
                        .into(),
                        diagnostic: None,
                    },
                );
                assessment.status = Status::Assessed;
                assessment.action = Some(Action::AwaitInput);
                Some(assessment)
            };
            dashboard.state.sessions.insert(session.id.clone(), session);
            dashboard.apply_prepared_materialized_session(
                PreparedMaterializedSessionDetail::from_assessed_materialized(
                    materialized.clone(),
                    assessment.as_ref(),
                    3,
                    Default::default(),
                ),
            );
            classified.push((materialized, assessment));
            let id = format!("waiting-{index}");
            crate::test_support::serve_attention(
                &mut dashboard,
                &[&id],
                if index == 3 {
                    mj_core::attention::SessionAttention::Idle
                } else {
                    mj_core::attention::SessionAttention::NeedsInput
                },
            );
        }
        crate::test_support::publish_fixture_verdicts(&mut dashboard);
        dashboard.set_operator_presence(mj_core::state::OperatorPresence {
            away: true,
            revision: 1,
        });
        append_dashboard_golden(&mut output, label, width, height, &mut dashboard);
        if label == "AFK" {
            dashboard
                .session_details
                .get_mut("waiting-0")
                .unwrap()
                .pending_elicitations
                .clear();
            crate::test_support::serve_attention(
                &mut dashboard,
                &["waiting-0"],
                mj_core::attention::SessionAttention::Idle,
            );
            append_dashboard_golden(
                &mut output,
                "AFK classifier intervention only",
                width,
                height,
                &mut dashboard,
            );
            for (mut materialized, assessment) in classified {
                crate::test_support::serve_attention(
                    &mut dashboard,
                    &[&materialized.session_id],
                    mj_core::attention::SessionAttention::Idle,
                );
                materialized.applied_event_ordinal += 1;
                materialized.pending_elicitations.clear();
                let assessment = assessment.map(|mut assessment| {
                    assessment.status = Status::Superseded;
                    assessment.reason = "question_dismissed".into();
                    assessment
                });
                dashboard.apply_prepared_materialized_session(
                    PreparedMaterializedSessionDetail::from_assessed_materialized(
                        materialized,
                        assessment.as_ref(),
                        3,
                        Default::default(),
                    ),
                );
            }
            append_dashboard_golden(
                &mut output,
                "AFK waiting requests cleared",
                width,
                height,
                &mut dashboard,
            );
        }
        if label == "AFK small" {
            dashboard.handle_key(key(KeyCode::End));
            append_dashboard_golden(
                &mut output,
                "AFK small scrolled",
                width,
                height,
                &mut dashboard,
            );
        }
    }
    mj_core::golden::assert_golden(env!("CARGO_MANIFEST_DIR"), "operator-away-dialog", &output);
}

#[test]
fn container_session_badge_uses_recorded_policy_after_setting_changes() {
    use mj_core::config::{ExecutionPolicy, PermissionMode};
    use mj_core::state::TargetRuntimeSettings;

    let mut config = config();
    let mut session = stopped_session();
    session.target_template_id = "podman".into();
    let mut runtime = TargetRuntimeSettings::from(&config.targets["podman"]);
    runtime.execution_policy = ExecutionPolicy::ConfiguredApprovals;
    session.target_runtime = Some(runtime.into());
    assert_eq!(
        session_permission_badge(&session, None, &config)
            .unwrap()
            .content,
        "[G]"
    );
    config.guardian.container_permissions = PermissionMode::Guardian;
    std::sync::Arc::make_mut(session.target_runtime.as_mut().unwrap()).execution_policy =
        ExecutionPolicy::Unconstrained;
    assert!(session_permission_badge(&session, None, &config).is_none());
}

#[test]
fn failed_transition_summary_does_not_render_controls() {
    let session = running_session();
    let line = session_transition_line(
        "",
        &session,
        "session",
        mj_core::state::SessionTransitionKind::Resuming,
        None,
        0,
        "target",
        120,
        Some("failed\n\x1b[31mbad\x1b[0m\tend"),
    );
    let mut terminal = Terminal::new(TestBackend::new(120, 1)).unwrap();
    terminal
        .draw(|frame| frame.render_widget(ratatui::widgets::Paragraph::new(line), frame.area()))
        .unwrap();
    let text: String = terminal
        .backend()
        .buffer()
        .content
        .iter()
        .map(|cell| cell.symbol())
        .collect();
    assert!(text.contains("failed bad end"), "{text}");
    assert!(!text.chars().any(char::is_control));
}
