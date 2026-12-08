//! Shared fixtures for the dashboard unit tests.

use std::collections::BTreeMap;
use std::path::PathBuf;
use std::sync::Arc;

use crossterm::event::{KeyCode, KeyEvent, KeyModifiers, MouseEvent, MouseEventKind};
use ratatui::layout::Rect;

use mj_core::config::{
    CONFIG_VERSION, Config, ContainerTemplate, HarnessKind, HarnessProfile, ProjectBundle,
    ProjectRepository, TargetTemplate,
};
use mj_core::state::{
    CheckpointMetadata, MaterializedExecutionState, MaterializedSession, STATE_VERSION,
    SessionRecord, SessionState, State, TranscriptBody, TranscriptItem,
};

use mj_core::targets::{DeploymentCapacityKind, DeploymentCapacityTarget, ProvisionStage};

use mj_core::config::Trigger;

use crate::ingest::SessionOperationDisplay;
use crate::keybinds::{KeyRoute, combo_key_event};
use crate::{CommandId, DashboardAction, DashboardState, SessionOperationKind};

// Existing dashboard fixtures describe probe inputs and outcomes. Adapt them
// to the same host rows the daemon publishes to the dashboard.
impl DashboardState {
    pub(crate) fn set_deployment_capacity_targets(
        &mut self,
        targets: Vec<DeploymentCapacityTarget>,
    ) {
        use mj_client::runtime_feed::RuntimeHostCapacity;
        use mj_core::targets::HostCapacityRow;
        self.set_host_capacities(
            targets
                .into_iter()
                .map(|target| RuntimeHostCapacity {
                    last_1h: None,
                    reading: HostCapacityRow::new(&target, &Default::default(), &[]),
                    refreshing: false,
                    disk_total_bytes: None,
                })
                .collect(),
        );
    }

    pub(crate) fn apply_deployment_capacity(
        &mut self,
        target_id: &str,
        result: Result<Option<mj_core::targets::DeploymentCapacityUsage>, String>,
        sampled_at: u64,
    ) {
        let mut capacities = self.capacity_details.values().cloned().collect::<Vec<_>>();
        let detail = capacities
            .iter_mut()
            .find(|detail| detail.reading.id == target_id)
            .unwrap();
        detail.refreshing = false;
        let reading = &mut detail.reading;
        match result {
            Ok(usage) => {
                reading.sampled_at_epoch_seconds = Some(sampled_at);
                reading.probe_error = None;
                reading.has_reading = usage.is_some();
                reading.on_demand = usage.is_none();
                reading.cpu_percent = usage.as_ref().and_then(|usage| usage.cpu_percent);
                reading.memory_used_bytes =
                    usage.as_ref().map_or(0, |usage| usage.memory_used_bytes);
                reading.memory_total_bytes =
                    usage.as_ref().map_or(0, |usage| usage.memory_total_bytes);
                reading.logical_cores = usage.as_ref().map_or(0, |usage| usage.logical_cores);
            }
            Err(error) => {
                reading.on_demand = false;
                reading.probe_error = Some(error);
            }
        }
        self.set_host_capacities(capacities);
    }

    pub(crate) fn set_test_capacity_storage(
        &mut self,
        views: Vec<mj_core::targets::storage::TargetStorageView>,
    ) {
        use mj_core::targets::HostFilesystemRow;
        let mut capacities = self.capacity_details.values().cloned().collect::<Vec<_>>();
        for detail in &mut capacities {
            detail.reading.filesystems = views
                .iter()
                .filter(|view| view.host == detail.reading.host)
                .flat_map(|view| {
                    view.filesystems.iter().map(|filesystem| HostFilesystemRow {
                        host: view.host.clone(),
                        mount: filesystem.space.mount.clone(),
                        available_bytes: filesystem.space.available_bytes,
                        total_bytes: filesystem.space.total_bytes,
                        condition: filesystem.condition,
                    })
                })
                .collect();
        }
        self.set_target_storage(views);
        self.set_host_capacities(capacities);
    }
}

pub(crate) fn key(code: KeyCode) -> KeyEvent {
    KeyEvent::new(code, KeyModifiers::NONE)
}

/// The drawn buffer as one string per row.
pub(crate) fn buffer_lines(buffer: &ratatui::buffer::Buffer) -> Vec<String> {
    let mut lines = mj_chat::golden::buffer_lines(buffer);
    pin_notification_ages(&mut lines);
    lines
}

pub(crate) fn assert_dialog_spacing(lines: &[String], title: &str, action: &str) {
    let cells: Vec<Vec<char>> = lines.iter().map(|line| line.chars().collect()).collect();
    let top = lines
        .iter()
        .position(|line| line.contains(title))
        .expect("dialog title");
    let title_column = lines[top][..lines[top].find(title).unwrap()]
        .chars()
        .count();
    let left = cells[top][..title_column]
        .iter()
        .rposition(|c| matches!(c, '╭' | '┌'))
        .expect("left border");
    let right = title_column
        + cells[top][title_column..]
            .iter()
            .position(|c| matches!(c, '╮' | '┐'))
            .expect("right border");
    let bottom = (top + 1..cells.len())
        .find(|&row| matches!(cells[row][left], '╰' | '└'))
        .expect("bottom border");
    let text = lines.join("\n");
    for row in [top + 1, bottom - 2] {
        assert!(
            cells[row][left + 1..right].iter().all(|c| *c == ' '),
            "row {row}:\n{text}"
        );
    }
    assert!(
        lines[bottom - 1].contains(action),
        "buttons touch bottom border:\n{text}"
    );
    for row in &cells[top + 1..bottom] {
        assert_eq!(row[left + 1], ' ', "left padding:\n{text}");
        assert_eq!(row[right - 1], ' ', "right padding:\n{text}");
    }
}

/// The whole dashboard surface drawn into a terminal of the given size, as one
/// string per row.
pub(crate) fn drawn(dashboard: &mut DashboardState, width: u16, height: u16) -> Vec<String> {
    dashboard.quota_providers.settle();
    let mut terminal = ratatui::Terminal::new(ratatui::backend::TestBackend::new(width, height))
        .expect("terminal");
    terminal
        .draw(|frame| crate::render::render(frame, dashboard))
        .expect("draw the surface");
    let mut lines = buffer_lines(terminal.backend().buffer());
    pin_spinner_glyphs(&mut lines);
    lines
}

/// Notification ages use the wall clock in production. Goldens retain the
/// header and its spacing while replacing just that changing value.
pub(crate) fn pin_notification_ages(lines: &mut [String]) {
    for line in lines {
        // A menu can cover the title; recognize the card header itself.
        let Some(end) = line.find("s ago") else {
            continue;
        };
        let start = line[..end]
            .trim_end_matches(|ch: char| ch.is_ascii_digit())
            .len();
        if start == end
            || ![" · ", " - "]
                .iter()
                .any(|separator| line[..start].matches(separator).count() >= 2)
            || !["│? ", "│! ", "|? ", "|! "]
                .iter()
                .any(|header| line[..start].contains(header))
        {
            continue;
        }
        let replacement = format!("<age>{}", " ".repeat(end - start));
        line.replace_range(start..end + 5, &replacement);
    }
}

/// Replace the compact Scan spinner's frames with `?`. Spinners take their
/// frame from a process-wide clock (`mj_chat::spinner::elapsed_ms`), so a
/// golden would otherwise record whichever frame was showing when it drew.
pub(crate) fn pin_spinner_glyphs(lines: &mut [String]) {
    for line in lines {
        if line.contains(['⠁', '⠂', '⠄', '⡀']) {
            *line = line.replace(['⠁', '⠂', '⠄', '⡀'], "?");
        }
    }
}

/// The cell position of the first drawn row containing `label`, as the column
/// where the label starts and the row it is on.
pub(crate) fn point(lines: &[String], label: &str) -> (u16, u16) {
    let (row, line) = lines
        .iter()
        .enumerate()
        .find(|(_, line)| line.contains(label))
        .unwrap_or_else(|| panic!("missing {label:?}: {lines:#?}"));
    (cell_column(line, label), row as u16)
}

/// A mouse event at one cell position, with no modifiers held.
pub(crate) fn mouse_at(kind: MouseEventKind, (column, row): (u16, u16)) -> MouseEvent {
    MouseEvent {
        kind,
        column,
        row,
        modifiers: KeyModifiers::NONE,
    }
}

/// Column of `needle` within a drawn row, counted in cells rather than bytes.
pub(crate) fn cell_column(line: &str, needle: &str) -> u16 {
    let byte = line
        .find(needle)
        .unwrap_or_else(|| panic!("missing {needle} in {line:?}"));
    line[..byte].chars().count() as u16
}

/// A drawn summary cell that holds session text rather than the rule fill.
pub(crate) fn summary_text_cell(cell: &ratatui::buffer::Cell) -> bool {
    let symbol = cell.symbol();
    !symbol.trim().is_empty() && symbol != "─"
}

pub(crate) fn ctrl_key(character: char) -> KeyEvent {
    KeyEvent::new(
        KeyCode::Char(character),
        if cfg!(target_os = "macos") {
            KeyModifiers::SUPER
        } else {
            KeyModifiers::CONTROL
        },
    )
}

/// An Alt chord, for the composer's readline keys. Alt is the same modifier
/// everywhere, so this must not go through [`ctrl_key`], which reports SUPER
/// on macOS.
pub(crate) fn alt_key(character: char) -> KeyEvent {
    KeyEvent::new(KeyCode::Char(character), KeyModifiers::ALT)
}

/// The default prefix key exactly as a terminal delivers it.
///
/// Deliberately literal rather than [`ctrl_key`]: that helper reports SUPER on
/// macOS, and the prefix is matched as Control on every platform.
pub(crate) fn prefix_key() -> KeyEvent {
    KeyEvent::new(KeyCode::Char('b'), KeyModifiers::CONTROL)
}

/// Presses a sequence of keys through the prefix router and dispatches what it
/// decides exactly as the mj-cli event loop does, so a test drives the same
/// path the live terminal does.
pub(crate) fn route(dashboard: &mut DashboardState, keys: &[KeyEvent]) -> DashboardAction {
    let mut action = DashboardAction::None;
    for key in keys {
        match dashboard.route_bound_key(key) {
            KeyRoute::Command { id, index } => {
                if !dashboard.command_allowed_now(id) {
                    continue;
                }
                action = if id == CommandId::SwitchWorkspace {
                    index
                        .map(|index| dashboard.select_workspace_index(index))
                        .unwrap_or(DashboardAction::None)
                } else {
                    dashboard.dispatch_command(id)
                };
            }
            KeyRoute::Consumed => {}
            KeyRoute::Forward => action = dashboard.handle_key(*key),
        }
    }
    action
}

/// The key presses that run a command through its first live binding.
pub(crate) fn chord_keys(dashboard: &DashboardState, id: CommandId) -> Vec<KeyEvent> {
    let action = crate::actions::spec(id)
        .action
        .unwrap_or_else(|| panic!("{id:?} has no bindable action"));
    let binding = *dashboard
        .keybinds()
        .bindings(action)
        .first()
        .unwrap_or_else(|| panic!("{id:?} is not bound to any key"));
    let key = combo_key_event(binding.combo);
    match binding.trigger {
        Trigger::Prefix => vec![combo_key_event(dashboard.keybinds().prefix), key],
        Trigger::Direct => vec![key],
    }
}

/// Runs a command the way a person does: its first live binding, through the
/// router, dispatched as mj-cli would.
pub(crate) fn chord(dashboard: &mut DashboardState, id: CommandId) -> DashboardAction {
    let keys = chord_keys(dashboard, id);
    route(dashboard, &keys)
}

pub(crate) fn open_new_session_wizard(dashboard: &mut DashboardState) -> DashboardAction {
    chord(dashboard, CommandId::NewSessionWizard)
}

pub(crate) fn open_palette(dashboard: &mut DashboardState) -> DashboardAction {
    chord(dashboard, CommandId::Palette)
}

pub(crate) fn mouse_in(kind: MouseEventKind, area: Rect) -> MouseEvent {
    MouseEvent {
        kind,
        column: area.x.saturating_add(1),
        row: area.y.saturating_add(1),
        modifiers: KeyModifiers::NONE,
    }
}

/// Like `mouse_in`, but clicks a specific row within `area` instead of
/// always the top-left cell, so tests can hit tail lines further down a
/// multi-line hitbox.
pub(crate) fn mouse_at_row(kind: MouseEventKind, area: Rect, row_offset: u16) -> MouseEvent {
    MouseEvent {
        kind,
        column: area.x.saturating_add(1),
        row: area.y.saturating_add(row_offset),
        modifiers: KeyModifiers::NONE,
    }
}

pub(crate) fn config() -> Config {
    // SetupDialog sizes itself from the NO_COLOR-aware summary before drawing.
    crate::pin_no_color_override_for_test(true);
    Config {
        images: Default::default(),
        mcp: Default::default(),
        keys: Default::default(),
        jev: Default::default(),
        quota: Default::default(),
        subagents: Default::default(),
        version: CONFIG_VERSION,
        sessions_side: Default::default(),
        sidebar_size: Default::default(),
        advanced: Default::default(),
        notify: Default::default(),
        spinner: Default::default(),
        theme: Default::default(),
        phone: mj_core::config::PhoneConfig {
            // Display fixtures use a fixed address regardless of the test instance.
            bind: mj_core::config::default_phone_bind_for(None),
            ..Default::default()
        },
        daemon: Default::default(),
        github: Default::default(),
        guardian: Default::default(),
        review: Default::default(),
        sessionwiki: Default::default(),
        legacy_startup: (),
        default_targets: Default::default(),
        disabled_targets: Default::default(),
        machines: Default::default(),
        profiles: BTreeMap::from([
            (
                "claude-1".into(),
                HarnessProfile {
                    ..mj_core::config::HarnessProfile::new(
                        HarnessKind::Claude,
                        PathBuf::from("/profiles/claude"),
                    )
                },
            ),
            (
                "codex-1".into(),
                HarnessProfile {
                    ..mj_core::config::HarnessProfile::new(
                        HarnessKind::Codex,
                        PathBuf::from("/profiles/codex"),
                    )
                },
            ),
            (
                "codex-2".into(),
                HarnessProfile {
                    ..mj_core::config::HarnessProfile::new(
                        HarnessKind::Codex,
                        PathBuf::from("/profiles/codex-two"),
                    )
                },
            ),
        ]),
        bundles: BTreeMap::from([(
            "hel".into(),
            ProjectBundle {
                primary_repo: "hel".into(),
                repositories: vec![ProjectRepository {
                    id: "hel".into(),
                    github: Some("BrokkAi/hel".into()),
                    local: None,
                    destination: PathBuf::from("hel"),
                    git_ref: None,
                    mbx_namespace: None,
                }],
            },
        )]),
        targets: BTreeMap::from([(
            "podman".into(),
            TargetTemplate::LocalPodman {
                container: ContainerTemplate {
                    gpus: None,
                    shm_size: None,
                    memory_hard_limit: None,
                    build_cache: None,
                    image: "ubuntu:24.04".into(),
                    pull_policy: Default::default(),
                    platform: None,
                    cpus: None,
                    memory: None,
                    environment: Default::default(),
                    workspace_storage: Default::default(),
                },
            },
        )]),
    }
}

pub(crate) fn stopped_session() -> SessionRecord {
    SessionRecord {
        published_mirror_at_ms: None,
        lifecycle_generation_pinned: false,
        oracle_choice: None,
        oracle: true,
        notifications_ignored: false,
        project: None,
        target_runtime: None,
        machine_id: None,
        launch_base: None,
        launch_branch: None,
        checkout: None,
        publication: None,
        build_cache: None,
        container_workspace: None,
        subagents: None,
        create_managed_worktree: None,
        workspace_id: mj_core::workspace::DEFAULT_WORKSPACE_ID.to_owned(),
        archived: false,
        id: "session-1".into(),
        title: "Raise the dead".into(),
        harness_kind: HarnessKind::Codex,
        last_profile: "codex-1".into(),
        staged_aws_profile: None,
        bundle_id: "hel".into(),
        project_directory: None,
        managed_worktree: None,
        review: None,
        no_project_memory: false,
        no_github_events: false,
        no_github_credentials: false,
        target_template_id: "podman".into(),
        resource_allocation: None,
        additional_mounts: vec![],
        state: SessionState::Stopped,
        target: None,
        native_session_id: Some("native-1".into()),
        acp_session_title: Some("ACP pretty name".into()),
        session_title_override: None,
        created_at: "2026-08-09T00:00:00Z".into(),
        updated_at: "2026-08-09T01:00:00Z".into(),
        viewed_through_event_ordinal: 0,
        draft_input: String::new(),
        last_error: None,
        dismissed_failure: None,
        failure_generation: 0,
        last_checkpoint_error: None,
        checkpoint: Some(Box::new(CheckpointMetadata {
            archive_path: PathBuf::from("sessions/session-1.hel.zip"),
            sha256: "a".repeat(64),
            created_at: "2026-08-09T01:00:00Z".into(),
            event_frontier: 2,
        })),
    }
}

/// The same fixture as [`stopped_session`], but live. Dashboard interactions
/// such as rename and the container editor only apply to a session that is
/// actually on the dashboard.
pub(crate) fn running_session() -> SessionRecord {
    SessionRecord {
        oracle: true,
        project: None,
        state: SessionState::Running,
        ..stopped_session()
    }
}

pub(crate) fn legacy_managed_session(mut session: SessionRecord) -> SessionRecord {
    let root = PathBuf::from(format!("/srv/project/.mj/worktrees/{}", session.id));
    session.project_directory = Some(root.clone());
    session.managed_worktree = Some(Box::new(mj_core::state::ManagedWorktree {
        kind: mj_core::state::ManagedCheckoutKind::Worktree,
        source_project_directory: "/srv/project".into(),
        source_repository: "/srv/project".into(),
        worktree_root: root,
        branch: format!("mj/{}", session.id),
        target: mj_core::state::ManagedWorktreeTarget::Local,
        base_commit: Some("1".repeat(40)),
    }));
    session
}

/// A form question the agent is waiting on, as the daemon projects it.
pub(crate) fn question(session_id: &str) -> mj_core::elicitation::ElicitationRequest {
    mj_core::elicitation::ElicitationRequest::from_acp_params(
        format!("{session_id}-question"),
        serde_json::json!({
            "mode": "form",
            "sessionId": session_id,
            "message": "Choose a path",
            "requestedSchema": {"type": "object", "properties": {"path": {"type": "string"}}}
        }),
    )
    .expect("valid test question")
}

/// Moves the open resume dialog to the Mjolnir tab with its list focused. The
/// dialog opens on the running sessions with the list itself focused, and a
/// stopped record is one tab to the right of them.
/// What the daemon's `ResumeCandidates` answer holds for `state`: the
/// inactive top-level records, and what every record says about native
/// sessions and local checkouts.
pub(crate) fn resume_candidates_for(
    config: &Config,
    state: &mj_core::state::State,
) -> mj_client::daemon::ResumeCandidates {
    let mut candidates = mj_client::daemon::ResumeCandidates::default();
    for (id, record) in &state.sessions {
        if let Some(native) = &record.native_session_id {
            candidates
                .adopted_native_sessions
                .push((record.harness_kind, native.clone()));
        }
        if let Some(checkout) = &record.managed_worktree
            && checkout.target == mj_core::state::ManagedWorktreeTarget::Local
        {
            candidates
                .local_checkout_roots
                .push(checkout.worktree_root.clone());
        }
        if !record.state.is_active() && !state.is_subagent_session(id) {
            candidates
                .candidates
                .push(mj_client::daemon::ResumeCandidate::of(record, config));
        }
    }
    candidates
}

/// Open the resume dialog and answer its request for stopped sessions from
/// the dashboard's own records, as the daemon would.
pub(crate) fn open_resume_dialog(
    dashboard: &mut DashboardState,
    discovery_id: u64,
    profiles: Vec<crate::ImportProfileOption>,
) {
    dashboard.show_resume_dialog(discovery_id, profiles);
    let candidates = resume_candidates_for(&dashboard.config, &dashboard.state);
    assert!(dashboard.apply_resume_candidates(discovery_id, Ok(candidates)));
}

pub(crate) fn focus_resume_hel_rows(dashboard: &mut DashboardState) {
    if let crate::Mode::ResumeDialog(dialog) = &mut dashboard.mode {
        dialog.tab = crate::resume::ResumeTab::Hel;
        dialog
            .form
            .get_mut()
            .focus(crate::resume::ResumeFocus::Sessions);
    }
    dashboard.rebuild_resume_rows();
}

/// Reaches the resume wizard the way the UI does: open the resume dialog, move
/// to the Mjolnir tab, then activate the first row, which is the session's own
/// stopped record.
pub(crate) fn open_resume_wizard(dashboard: &mut DashboardState) -> crate::DashboardAction {
    open_resume_dialog(dashboard, 1, Vec::new());
    focus_resume_hel_rows(dashboard);
    dashboard.handle_key(key(KeyCode::Enter))
}

pub(crate) fn dashboard_with_session(mut session: SessionRecord) -> DashboardState {
    session.updated_at = "2026-08-09T01:00:00Z".into();
    let session_id = session.id.clone();
    let mut dashboard = DashboardState::new(
        config(),
        State {
            close_kinds: Default::default(),
            last_oracle_choices: Default::default(),
            operator_presence: Default::default(),
            last_subagent_policies: Default::default(),
            subagents: Default::default(),
            environment_owners: [(session_id.clone(), session_id.clone())]
                .into_iter()
                .collect(),
            version: STATE_VERSION,
            sessions: [(session.id.clone(), session)].into_iter().collect(),
            mount_history: Default::default(),
            container_sizes: Default::default(),
        },
        BTreeMap::new(),
    );
    publish_fixture_verdicts(&mut dashboard);
    dashboard.quota_providers.settle();
    // This fixture represents a conversation already opened by the host.
    serve_attention(
        &mut dashboard,
        &[&session_id],
        mj_core::attention::SessionAttention::Idle,
    );
    dashboard
        .navigation
        .assign(dashboard.focused_pane(), Some(&session_id));
    dashboard
}

pub(crate) fn publish_fixture_verdicts(dashboard: &mut DashboardState) {
    use mj_client::runtime_feed::{SessionOffer, SessionVerdict};
    let verdicts = dashboard
        .state
        .sessions
        .iter()
        .map(|(id, record)| {
            let active = record.state.is_active();
            let transition = record.state.transition_kind();
            let transition_failure = transition.filter(|kind| {
                record.last_error.is_some()
                    && matches!(
                        kind,
                        mj_core::state::SessionTransitionKind::Suspending
                            | mj_core::state::SessionTransitionKind::Destroying
                    )
            });
            (
                id.clone(),
                SessionVerdict {
                    recovery_available: record.has_recovery_copy()
                        || (record.state == SessionState::Error && record.target.is_some()),
                    published_mirror_at_ms: record.published_mirror_at_ms,
                    move_retry: dashboard.move_operations.get(id).is_some_and(|operation| {
                        operation.offers_retry()
                            || (record.lifecycle_generation_pinned
                                && matches!(
                                    operation.phase,
                                    mj_core::state::MovePhase::Failed
                                        | mj_core::state::MovePhase::Cancelled
                                )
                                && !operation.is_resolved())
                    }),
                    live_dashboard: active,
                    transition: transition.filter(|_| record.last_error.is_none()),
                    transition_failure,
                    needs_person: dashboard.verdict(id).needs_person
                        || dashboard.served_attention.get(id).is_some_and(|attention| {
                            matches!(
                                attention,
                                mj_core::attention::SessionAttention::NeedsInput
                                    | mj_core::attention::SessionAttention::Important
                                    | mj_core::attention::SessionAttention::Unread
                                    | mj_core::attention::SessionAttention::Failed
                                    | mj_core::attention::SessionAttention::Unreachable
                            )
                        }),
                    stop: if active {
                        SessionOffer::Ready
                    } else {
                        SessionOffer::Hidden
                    },
                    restart: SessionOffer::Ready,
                    move_session: if active {
                        SessionOffer::Ready
                    } else {
                        SessionOffer::Hidden
                    },
                    change_workspace: if dashboard.workspace_ids().len() > 1 {
                        SessionOffer::Ready
                    } else {
                        SessionOffer::NoOtherWorkspace
                    },
                    container_settings: if dashboard
                        .config
                        .targets
                        .get(&record.target_template_id)
                        .is_some_and(mj_core::config::is_container_target)
                    {
                        SessionOffer::Ready
                    } else {
                        SessionOffer::Hidden
                    },
                    resume: if active {
                        SessionOffer::Active
                    } else {
                        SessionOffer::Ready
                    },
                    ..Default::default()
                },
            )
        })
        .collect();
    dashboard.set_session_verdicts(verdicts);
}

/// Marks a session's turn as running, so it reads as working.
pub(crate) fn set_working(dashboard: &mut DashboardState, session_id: &str) {
    let mut verdict = dashboard.verdict(session_id);
    verdict.interrupt = true;
    verdict.active_work = true;
    verdict.interrupt_all = true;
    verdict.interrupt_count += 1;
    verdict.unfinished = true;
    verdict.working = true;
    dashboard
        .session_verdicts
        .insert(session_id.to_owned(), verdict);
    if let Some(parent) = dashboard.subagent_parent_for(session_id) {
        let mut verdict = dashboard.verdict(&parent);
        verdict.interrupt_all = true;
        verdict.interrupt_count += 1;
        verdict.working_children += 1;
        verdict.working_descendants += 1;
        verdict.unfinished_children += 1;
        dashboard.session_verdicts.insert(parent, verdict);
    }
    serve_attention(
        dashboard,
        &[session_id],
        mj_core::attention::SessionAttention::Working,
    );
    dashboard
        .session_details
        .get_mut(session_id)
        .expect("the session has details")
        .current_turn_started_at = Some(1);
    dashboard
        .session_details
        .get_mut(session_id)
        .unwrap()
        .activity
        .state = Some(mj_core::activity::ActivityState::Turn {
        started_at_ms: Some(1),
        last_activity_at_ms: None,
    });
}

/// Supply the daemon publication independently of the raw transcript fixture.
pub(crate) fn serve_attention(
    dashboard: &mut DashboardState,
    ids: &[&str],
    attention: mj_core::attention::SessionAttention,
) {
    for id in ids {
        let mut verdict = dashboard.verdict(id);
        verdict.needs_person = matches!(
            attention,
            mj_core::attention::SessionAttention::NeedsInput
                | mj_core::attention::SessionAttention::Important
                | mj_core::attention::SessionAttention::Unread
                | mj_core::attention::SessionAttention::Failed
                | mj_core::attention::SessionAttention::Unreachable
        );
        dashboard
            .session_verdicts
            .insert((*id).to_string(), verdict);
        dashboard
            .served_attention
            .insert((*id).to_owned(), attention);
    }
}

/// A dashboard showing one running parent session with one running
/// sub-agent. Returns the parent's id.
pub(crate) fn dashboard_with_one_subagent() -> (DashboardState, String) {
    let parent = running_session();
    let mut child = running_session();
    child.id = "child-session".into();
    child.notifications_ignored = true;
    let relation = mj_core::subagent::SubagentMetadata {
        kind: mj_core::subagent::SubagentKind::Worker,
        child_session_id: child.id.clone(),
        parent_session_id: parent.id.clone(),
        task_name: "Inspect parser".into(),
        profile_id: child.last_profile.clone(),
        model: None,
        effort: None,
        working_directory: Default::default(),
        request_key: "request-1".into(),
        created_at: child.created_at.clone(),
        noticed_turn: None,
        reported_finish: None,
        handback_tool: false,
        orchestrator: false,
    };
    let mut dashboard = dashboard_with_session(parent.clone());
    let mut state = dashboard.state.clone();
    state.sessions.insert(child.id.clone(), child.clone());
    state.subagents.insert(child.id.clone(), relation);
    dashboard.set_state(state);
    publish_fixture_verdicts(&mut dashboard);
    (dashboard, parent.id)
}

/// A dashboard with one running parent and one finished harness-native
/// child, as R10 saw one: Codex's "Review calc", completed, availability
/// unknown, with its transcript in the store. Returns the parent's id and
/// the child's presentation id.
pub(crate) fn dashboard_with_finished_native_child() -> (DashboardState, String, String) {
    use mj_core::native_agent::*;
    let parent = running_session();
    let mut dashboard = dashboard_with_session(parent.clone());
    let agent = NativeAgent {
        availability: NativeAgentAvailability::Unknown,
        availability_reason: None,
        stable_id: None,
        owner_session_id: parent.id.clone(),
        session_id: "01a0d8d0-76ad-7e03-917d-8416c910f32c".into(),
        parent_session_id: None,
        name: "Review calc".into(),
        task: "Delegated task for Review calc".into(),
        capabilities: NativeAgentCapabilities {
            cancel: true,
            close: false,
        },
        state: NativeAgentState::Completed,
    };
    let id = agent.view_id();
    let mut projection = mj_core::state::MaterializedSession::empty(&id);
    projection.transcript = vec![
        thought(87, "Reading calc.py"),
        agent_message(153, "calc.py adds and subtracts correctly."),
    ];
    dashboard.set_native_agents(vec![NativeAgentView {
        generation_ordinal: 81,
        pending_input_times: Default::default(),
        agent,
        projection,
    }]);
    (dashboard, parent.id, id)
}

/// precision-3260 as the daemon's storage owner reports it: `/` holds the
/// worker roots and profile homes, `~/Projects` is a filesystem of its own.
pub(crate) fn precision_storage(
    root_free: u64,
    projects_free: u64,
) -> mj_core::targets::storage::TargetStorageView {
    use mj_core::targets::storage::{FilesystemSpace, TargetStorageView};
    TargetStorageView::evaluate(
        "precision-3260",
        Some("/home/jonathan".into()),
        &[
            FilesystemSpace {
                mount: "/".into(),
                available_bytes: root_free,
                total_bytes: 500 << 30,
                reserved_bytes: 25 << 30,
                paths: vec![
                    "/home/jonathan/.local/share/hel/workers".into(),
                    "/home/jonathan/.local/share/hel/profiles".into(),
                    "/tmp".into(),
                ],
                quota_limited: false,
            },
            FilesystemSpace {
                mount: "/home/jonathan/Projects".into(),
                available_bytes: projects_free,
                total_bytes: 1000 << 30,
                reserved_bytes: 0,
                paths: vec!["/home/jonathan/Projects".into()],
                quota_limited: false,
            },
        ],
        Some(1),
        |_| None,
        None,
    )
}

/// A running session on precision-3260 whose managed clone is under
/// `~/Projects`.
pub(crate) fn precision_session() -> SessionRecord {
    let mut session = running_session();
    session.target = Some(Box::new(mj_core::state::TargetLocator::SshBare {
        host: "precision-3260".into(),
        workspace: format!("/home/jonathan/Projects/app/.mj/clones/{}", session.id).into(),
        worker_id: None,
    }));
    session
}

pub(crate) fn test_capacity_target() -> DeploymentCapacityTarget {
    DeploymentCapacityTarget {
        stable_identity: None,
        id: "local".into(),
        host: "local".into(),
        target_ids: vec!["podman".into()],
        kind: DeploymentCapacityKind::Host,
        local: true,
        probes: Vec::new(),
        local_storage_paths: Vec::new(),
        storage_warning: None,
        probe_error: None,
    }
}

pub(crate) fn transcript_item(position: u64, body: TranscriptBody) -> Arc<TranscriptItem> {
    let at_ms = i64::try_from(position).unwrap() * 1_000;
    let latest_content_event_ordinal =
        matches!(&body, TranscriptBody::Agent { .. }).then_some(position);
    Arc::new(TranscriptItem {
        stable_id: format!("item-{position}"),
        position,
        latest_content_event_ordinal,
        created_at_ms: at_ms,
        last_changed_at_ms: at_ms,
        body,
    })
}

pub(crate) fn agent_message(position: u64, text: impl Into<String>) -> Arc<TranscriptItem> {
    transcript_item(
        position,
        TranscriptBody::Agent {
            chunks: vec![serde_json::json!({
                "content": {"type": "text", "text": text.into()}
            })],
            streaming: false,
        },
    )
}

pub(crate) fn thought(position: u64, text: impl Into<String>) -> Arc<TranscriptItem> {
    transcript_item(
        position,
        TranscriptBody::Thought {
            chunks: vec![serde_json::json!({
                "content": {"type": "text", "text": text.into()}
            })],
            streaming: false,
        },
    )
}

pub(crate) fn work_interruption(position: u64) -> Arc<TranscriptItem> {
    let mut item = transcript_item(
        position,
        TranscriptBody::System {
            text: "Work interrupted".into(),
        },
    );
    Arc::make_mut(&mut item).stable_id = format!(
        "{}{}",
        mj_core::transcript::WORK_INTERRUPTED_ITEM_PREFIX,
        position
    );
    item
}

pub(crate) fn materialized_session_for(
    session_id: &str,
    transcript: Vec<Arc<TranscriptItem>>,
) -> MaterializedSession {
    let frontier = transcript
        .iter()
        .map(|item| item.position)
        .max()
        .unwrap_or(0);
    let mut session = MaterializedSession::empty(session_id);
    session.applied_event_ordinal = frontier;
    if frontier > 0 {
        session.applied_event_digest = "a".repeat(64);
    }
    session.execution = MaterializedExecutionState::Running {
        started_at_ms: 100_000,
    };
    session.last_activity_at_ms = transcript
        .iter()
        .map(|item| item.last_changed_at_ms)
        .max()
        .or(Some(100_000));
    session.transcript = transcript;
    session
}

pub(crate) fn apply_materialized_transcript(
    dashboard: &mut DashboardState,
    transcript: Vec<Arc<TranscriptItem>>,
) {
    apply_materialized_transcript_for(dashboard, "session-1", transcript);
}

pub(crate) fn apply_materialized_transcript_for(
    dashboard: &mut DashboardState,
    session_id: &str,
    transcript: Vec<Arc<TranscriptItem>>,
) {
    dashboard.apply_materialized_session(&materialized_session_for(session_id, transcript));
}

/// A conversation of `count` numbered exchanges, so preview scroll
/// assertions can name the message they expect to see. Agent chunks
/// coalesce unless separated, so each pairs with its own prompt.
pub(crate) fn numbered_conversation(count: u64) -> Vec<Arc<TranscriptItem>> {
    (0..count)
        .flat_map(|index| {
            [
                transcript_item(
                    index * 2 + 1,
                    TranscriptBody::User {
                        content: vec![serde_json::json!({
                            "type": "text",
                            "text": format!("question {index}"),
                        })],
                    },
                ),
                agent_message(index * 2 + 2, format!("answer {index}")),
            ]
        })
        .collect()
}

pub(crate) fn operation(
    kind: SessionOperationKind,
    stage: Option<ProvisionStage>,
) -> SessionOperationDisplay {
    let active_stages = stage
        .map(|stage| [(stage, 1_000)].into_iter().collect())
        .unwrap_or_default();
    SessionOperationDisplay {
        kind,
        operation_id: None,
        cancellable: true,
        started_at_epoch_seconds: 1_000,
        placeholder: None,
        active_stages,
        resume_destination: None,
    }
}
/// The launch verdicts this rendering fixture receives from the feed.
pub(crate) fn availability_answer(
    dashboard: &DashboardState,
    uninstalled: &[&str],
    unreachable: &[&str],
) -> mj_client::availability::RuntimeAvailability {
    use mj_client::availability::{AvailabilityNote, AvailabilityVerdict, RuntimeAvailability};
    let config = &dashboard.config;
    let mut answer = RuntimeAvailability {
        profiles: config
            .enabled_profiles()
            .map(|(id, _)| (id.to_owned(), AvailabilityVerdict::Available))
            .collect(),
        ..Default::default()
    };
    let missing_kinds: Vec<_> = uninstalled
        .iter()
        .map(|id| mj_core::config::runtime_kind_name(&config.targets[*id]))
        .collect();
    for (id, target) in config.enabled_targets() {
        let kind = mj_core::config::runtime_kind_name(target);
        let local_engine = matches!(
            target,
            mj_core::config::TargetTemplate::LocalDocker { .. }
                | mj_core::config::TargetTemplate::LocalPodman { .. }
                | mj_core::config::TargetTemplate::AppleContainer { .. }
        );
        let verdict = if local_engine && missing_kinds.contains(&kind) {
            answer.uninstalled_engines.insert(id.to_owned());
            let reason = format!("{kind} is not installed here.");
            if !config.is_default_target(id) {
                let text = format!("{id}: {reason}");
                answer.target_notes.push(AvailabilityNote {
                    full: text.clone(),
                    text,
                    routine: false,
                });
            }
            AvailabilityVerdict::Missing { reason }
        } else {
            AvailabilityVerdict::Available
        };
        answer.targets.insert(id.to_owned(), verdict);
    }
    for machine in unreachable
        .iter()
        .filter(|id| config.machines.contains_key(**id))
    {
        publish_unreachable_machine(
            dashboard,
            &mut answer,
            machine,
            &format!("`ssh {machine} true` failed: Connection timed out."),
            &format!("Check that {machine} is up."),
            true,
        );
    }
    answer
}

pub(crate) fn publish_unreachable_machine(
    dashboard: &DashboardState,
    answer: &mut mj_client::availability::RuntimeAvailability,
    machine: &str,
    detail: &str,
    remediation: &str,
    routine: bool,
) {
    use mj_client::availability::{AvailabilityNote, AvailabilityVerdict};
    let machine_id = mj_core::config::MachineId::new(machine).unwrap();
    let ids: Vec<_> = dashboard
        .config
        .machine_runtimes(&machine_id)
        .map(|(id, _)| id)
        .collect();
    let summary = if routine {
        format!("{machine} did not answer")
    } else {
        format!("SSH to {machine} failed")
    };
    let suffix = format!("{detail} {remediation}");
    for id in &ids {
        answer.targets.insert(
            (*id).to_owned(),
            AvailabilityVerdict::Missing {
                reason: format!("{summary}. {suffix}"),
            },
        );
    }
    let text = if ids.is_empty() {
        answer
            .machines_without_runtime
            .insert(machine.to_owned(), format!("it did not answer. {suffix}"));
        format!("{summary}.")
    } else {
        format!("{summary}; not listing {}.", ids.join(", "))
    };
    let full = format!("{text} {suffix}");
    answer.target_notes.push(AvailabilityNote {
        text: if routine { text } else { full.clone() },
        full,
        routine,
    });
}

pub(crate) fn answer_availability(
    dashboard: &mut DashboardState,
    answer: impl FnOnce(&DashboardState) -> mj_client::availability::RuntimeAvailability,
) {
    let answer = answer(dashboard);
    dashboard.set_runtime_config((*dashboard.config).clone(), answer.into());
}

/// Publish authoritative form provenance, as the daemon runtime feed does.
pub(crate) fn serve_form_card(
    dashboard: &mut DashboardState,
    owner: &str,
    holder: Option<&str>,
    request: &mj_core::elicitation::ElicitationRequest,
) {
    use mj_client::runtime_feed::{CardForm, NotificationCard};
    dashboard.set_notification_cards(Some(
        [(
            owner.to_owned(),
            NotificationCard {
                since_ms: 0,
                badge: mj_core::attention::NotificationKind::NeedsInput,
                entries: Vec::new(),
                dismissal: None,
                holder: holder.map(str::to_owned),
                form: Some(CardForm::elicitation(request, 0)),
            },
        )]
        .into_iter()
        .collect(),
    ));
}
